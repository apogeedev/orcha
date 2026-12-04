#!/usr/bin/env bash
# End-to-end smoke test for the OpenCode dispatcher path.
#
# Hermetic by construction: it drives a *fake* opencode CLI (tests/fakeopencode,
# built as a binary literally named `opencode`) whose SQLite database lives
# inside the throwaway instance, reached through the supported
# ORCHA_OPENCODE_DB_PATH override. No opencode install, no network, no
# credentials, and the real ~/.local/share/opencode database is never touched.
# Everything runs against an isolated instance created under /tmp with its own
# bdd workspace and its own tmux session — never the live daemon and never the
# real repo workspace.
#
# What it exercises:
#   1. A `runtime:opencode` card is claimed and dispatched into an agent window.
#   2. The launch argv matches the OpenCode 1.18.23 contract exactly
#      (`run --interactive --auto --model M --variant V --title <corr> -- <kickoff>`);
#      the fake rejects any other shape, so launch-contract drift fails here.
#   3. Readiness completes — which for OpenCode means the dispatcher verified a
#      durable user turn in the database, not that a pane looked alive.
#   4. The kickoff is present as a user turn in the OpenCode database itself,
#      asserted by querying that database rather than by reading the pane.
#   5. The conversation reaches the ingestion/history path and the dashboard API.
#   6. A permission dialog is presented and answered through the web API, with
#      all three options (once / always / reject) reached by TUI navigation.
#   7. The card reaches awaiting_review, the window is torn down, and the
#      self-test finalize path closes it.
#   8. NEGATIVE CHECK: a runtime whose kickoff is visible in the pane but absent
#      from the database is NOT accepted as ready. This is the regression guard
#      against a silent fallback to unverified send-keys delivery.
#
# Requirements: bdd, tmux, git, python3, sqlite3, curl, go (unless ORCHA_BIN is
# set). No LLM is needed: every card carries explicit role:/runtime: labels, so
# the classifier never runs.
#
# Environment overrides:
#   ORCHA_BIN  path to a pre-built orcha binary
#   KEEP       set to 1 to skip teardown (useful for debugging)
#
# Exit code: 0 if every numbered step passes; non-zero pinpointing the first
# step that fails.

set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"

KEEP=${KEEP:-0}

smoke_init opencode
smoke_install_cleanup_trap

SMOKE_LABEL="opencode-smoke-${TS}"
MARKER="ORCHA_OPENCODE_SMOKE_MARKER_${TS//-/_}"
CONT_MARKER="ORCHA_OPENCODE_CONTINUE_MARKER_${TS//-/_}"
HISTORY_DB="${PROJECT_DIR}/.orcha/conversation_history/db.sqlite"

# The dispatcher's readiness budget. It must comfortably exceed the conversation
# ingester's 1s tick (the sentinel is resolved there before the kickoff verifier
# can read the claimed session), while staying short enough that the negative
# check does not stall the run.
READY_TIMEOUT=20s

# ---------------------------------------------------------------------------
# Assertion helpers
# ---------------------------------------------------------------------------

# oc_sql <query> — query the fake opencode database.
oc_sql() { sqlite3 "$FAKE_OPENCODE_DB" "$1"; }

# history_sql <query> — query orcha's conversation history database.
history_sql() { sqlite3 "$HISTORY_DB" "$1"; }

# oc_user_turn_count <needle> — how many user text parts contain needle.
#
# This is the assertion the whole smoke exists for: kickoff delivery is proven
# from OpenCode's own durable store, never from pane text.
oc_user_turn_count() {
  local needle=$1
  oc_sql "select count(*) from part p join message m on m.id = p.message_id
          where json_extract(m.data, '\$.role') = 'user'
            and json_extract(p.data, '\$.type') = 'text'
            and json_extract(p.data, '\$.text') like '%${needle}%';"
}

# oc_has_user_turn <needle> — exit 0 when at least one such turn exists.
oc_has_user_turn() { [[ "$(oc_user_turn_count "$1")" != "0" ]]; }

# agent_json <card-id> <python-expr> — evaluate expr against the /api/agents
# entry for a card, where `a` is that entry. Prints nothing when absent.
agent_json() {
  curl -fsS "${API_BASE}/api/agents" | python3 -c '
import json, sys
card, expr = sys.argv[1], sys.argv[2]
for a in json.load(sys.stdin):
    if a.get("card_id") == card:
        value = eval(expr, {}, {"a": a})
        if value:
            print(value)
        break
' "$1" "$2"
}

# card_notes_contain <card-id> <needle> — exit 0 when any note body on the
# card contains needle. Used for the negative check that the continuation
# path never leaves the old release-and-abandon note behind (see
# internal/dispatch/reconcile.go:63-80 releaseAbandoned).
card_notes_contain() {
  local card=$1 needle=$2
  sbdd show "$card" --json | python3 -c '
import json, sys
d = json.load(sys.stdin)
needle = sys.argv[1]
sys.exit(0 if any(needle in n.get("body", "") for n in d.get("notes", [])) else 1)
' "$needle"
}

# wait_for_prompt <card-id> <question-needle> — block until the dashboard API
# reports a pending prompt whose question contains the needle.
wait_for_prompt() {
  local card=$1 needle=$2
  wait_for 45 1000 "a pending prompt matching '$needle' on $card" \
    bash -c "curl -fsS '${API_BASE}/api/agents' | grep -qF '$needle'"
}

# answer_prompt <card-id> <key> — answer the card's currently pending prompt
# through the web API, guarded by the prompt ID the dashboard reported.
answer_prompt() {
  local card=$1 key=$2 window prompt_id code
  window=$(agent_json "$card" 'a["window"]')
  prompt_id=$(agent_json "$card" 'a.get("pendingPrompt", {}).get("id", "")')
  [[ -n "$window" ]] || fail "no /api/agents window for $card"
  [[ -n "$prompt_id" ]] || fail "no pending prompt reported for $card"

  code=$(curl -fsS -o /dev/null -w '%{http_code}' -X POST \
    -H 'Content-Type: application/json' \
    -d "$(python3 -c 'import json,sys; print(json.dumps({"key": sys.argv[1], "prompt_id": sys.argv[2]}))' "$key" "$prompt_id")" \
    "${API_BASE}/api/agents/${window}/answer-prompt" 2>/dev/null || true)
  [[ "$code" == "204" ]] \
    || fail "answering '$key' for $card returned HTTP ${code:-<none>}, want 204"
  note "answered '$key' via POST /api/agents/${window}/answer-prompt"
}

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git python3 sqlite3 curl
smoke_build_orcha
smoke_write_fake_opencode "${LOG_DIR}/opencode"

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR"
# ---------------------------------------------------------------------------
# The LLM endpoint is pointed at a closed port: this suite must never reach a
# classifier, and a card without role:/runtime: labels would be a bug here.
smoke_orcha_init --llama-url "http://127.0.0.1:1"

smoke_role_rune programmer "[role] Programmer — opencode smoke — Go implementation" \
  "Role rune for programmer work in the opencode smoke test."
smoke_conventions_rune "Throwaway conventions for the opencode smoke test."

# Three opencode agents share one fake binary and one database, differing only
# in the fake's mode: `opencode` records the kickoff durably,
# `opencode-paneonly` paints it to the pane and writes nothing (step 9 uses
# this to prove pane-visible delivery is never accepted on its own), and
# `opencode-prematurestop` ends its first run on a normal "stop" before the
# card is complete, to exercise the continuation path.
cat >"$CONFIG_PATH" <<YAML
project:
  name: ${PROJECT_NAME}
dispatch:
  max-active: 1
  poll-interval: 1s
  ready-timeout: ${READY_TIMEOUT}
  ready-poll-interval: 500ms
  status-poll-interval: 1s
  llm-healthcheck-interval: 0s
  issue-labels:
    - ${SMOKE_LABEL}
llm:
  base-url: http://127.0.0.1:1
  model: smoke
  manage-server: false
agents:
$(smoke_fake_opencode_agent_yaml opencode permission "$MARKER")
$(smoke_fake_opencode_agent_yaml opencode-paneonly pane-only)
$(smoke_fake_opencode_agent_yaml opencode-prematurestop premature-stop "$CONT_MARKER")
YAML
note "config written: $CONFIG_PATH"

# ---------------------------------------------------------------------------
step "start 'orcha daemon' in detached tmux session $DAEMON_SESSION"
# ---------------------------------------------------------------------------
smoke_start_daemon

# ---------------------------------------------------------------------------
step "a runtime:opencode card is claimed and dispatched"
# ---------------------------------------------------------------------------
# orcha-selftest makes awaiting_review finalize without a review round, so the
# lifecycle completes without a second (claude) fake runtime for the reviewer.
CARD_ID=$(sbdd_create "Exercise the opencode dispatcher" \
  "Launch under the fake opencode runtime and idle." 2 \
  role:programmer runtime:opencode orcha-selftest "$SMOKE_LABEL")
[[ -n "$CARD_ID" ]] || fail "could not create the opencode card"
note "opencode card: $CARD_ID"

smoke_wait_window "$CARD_ID" 60
WIN_NAME=$(smoke_window_for "$CARD_ID")
[[ -n "$WIN_NAME" ]] || fail "no dispatch window resolved for $CARD_ID"
case "$WIN_NAME" in
  "[programmer] ${CARD_ID}"*) ;;
  *) fail "window '$WIN_NAME' does not follow '[programmer] ${CARD_ID} ...'" ;;
esac
note "dispatched window: $WIN_NAME"

poll_until 30 1 "card $CARD_ID to be in_progress" \
  sbdd_status_is "$CARD_ID" in_progress
WORKTREE=$(sbdd_field "$CARD_ID" worktree)
[[ -n "$WORKTREE" ]] || fail "daemon did not persist a worktree path on $CARD_ID"
smoke_assert_worker_cwd "$CARD_ID" "$WORKTREE"

# ---------------------------------------------------------------------------
step "the launch argv matches the OpenCode 1.18.23 contract"
# ---------------------------------------------------------------------------
# The fake exits with an "error:" line on any other argv shape, which the
# dispatcher's startup-failure scan turns into an immediate bootstrap failure —
# so reaching this assertion at all already means the contract held. Reading the
# archived argv additionally pins the flag values, which pane capture would wrap
# and truncate.
ARGV_FILE=$(smoke_opencode_state_file "$WORKTREE" argv.json)
wait_for 30 500 "the fake opencode to archive its launch argv" test -s "$ARGV_FILE"

python3 - "$ARGV_FILE" "$CARD_ID" <<'PYEOF' || fail "launch argv does not match the OpenCode contract"
import json, sys

argv = json.load(open(sys.argv[1]))
card = sys.argv[2]
want_prefix = ["run", "--interactive", "--auto",
               "--model", "openrouter/z-ai/glm-5.3-flash",
               "--variant", "high", "--title"]
if argv[:len(want_prefix)] != want_prefix:
    print("argv prefix mismatch: %r" % (argv[:len(want_prefix)],), file=sys.stderr)
    sys.exit(1)
correlation, sep, kickoff = argv[len(want_prefix)], argv[len(want_prefix) + 1], argv[len(want_prefix) + 2]
if len(argv) != len(want_prefix) + 3:
    print("unexpected trailing argv: %r" % (argv,), file=sys.stderr)
    sys.exit(1)
if sep != "--":
    print("kickoff is not separated by --: %r" % (sep,), file=sys.stderr)
    sys.exit(1)
# The correlation ID is the session-binding key: it must be unique per spawn and
# identify this card.
if not correlation.startswith("orcha-%s-" % card):
    print("correlation ID %r does not identify %s" % (correlation, card), file=sys.stderr)
    sys.exit(1)
if ("bdd show %s" % card) not in kickoff:
    print("kickoff does not carry the card brief", file=sys.stderr)
    sys.exit(1)
print("argv OK: correlation=%s kickoff=%d bytes" % (correlation, len(kickoff)))
PYEOF
note "launch argv verified from $ARGV_FILE"

# ---------------------------------------------------------------------------
step "the kickoff is recorded as a user turn in the OpenCode database"
# ---------------------------------------------------------------------------
wait_for 30 500 "the fake opencode database to exist" test -s "$FAKE_OPENCODE_DB"
wait_for 30 500 "a user turn carrying the kickoff in the OpenCode database" \
  oc_has_user_turn "bdd show ${CARD_ID}"

# The database must be the test-local one; a fake writing to the developer's
# real OpenCode store would still pass every assertion above.
case "$FAKE_OPENCODE_DB" in
  "${LOG_DIR}"/*) ;;
  *) fail "the fake wrote to $FAKE_OPENCODE_DB, outside the throwaway instance" ;;
esac
note "kickoff verified in $FAKE_OPENCODE_DB (not the pane)"

# ---------------------------------------------------------------------------
step "readiness completes against the verified user turn"
# ---------------------------------------------------------------------------
# OpenCode readiness is the capture sentinel resolving to a claimed session plus
# the kickoff verifier confirming that session's user turn. The resolved
# reference is the observable half; the dispatcher not failing the bootstrap
# within its ready-timeout is the other.
wait_for 45 1000 "the capture for $CARD_ID to resolve to an OpenCode session" \
  bash -c "sqlite3 '$HISTORY_DB' \"select logfile_path from capture_state where card_id = '${CARD_ID}';\" | grep -q '^opencode-session'"
RESOLVED=$(history_sql "select logfile_path from capture_state where card_id = '${CARD_ID}';")
note "capture resolved: ${RESOLVED:0:80}..."

if grep -qE "msg=bootstrap.not_ready.*card=${CARD_ID}" "$DAEMON_LOG"; then
  grep -E "bootstrap.not_ready.*card=${CARD_ID}" "$DAEMON_LOG" >&2
  fail "the dispatcher failed readiness for $CARD_ID"
fi
[[ "$(smoke_window_for "$CARD_ID")" == "$WIN_NAME" ]] \
  || fail "the window for $CARD_ID was recycled instead of becoming ready"
note "no bootstrap.not_ready for $CARD_ID; window survived readiness"

# ---------------------------------------------------------------------------
step "the conversation reaches the history database and the dashboard API"
# ---------------------------------------------------------------------------
wait_for 60 1000 "the conversation row for $CARD_ID to carry the marker" \
  bash -c "sqlite3 '$HISTORY_DB' \"select count(*) from conversations where card_id = '${CARD_ID}' and raw_history like '%${MARKER}%';\" | grep -q '^1\$'"
note "assistant turn ingested into $HISTORY_DB"

curl -fsS "${API_BASE}/api/conversation/${CARD_ID}/messages" >"${LOG_DIR}/messages.json" \
  || fail "GET /api/conversation/${CARD_ID}/messages failed"
grep -qF "$MARKER" "${LOG_DIR}/messages.json" \
  || { head -c 2000 "${LOG_DIR}/messages.json" >&2; fail "the marker is not visible via the messages API"; }
note "conversation visible via GET /api/conversation/${CARD_ID}/messages"

# ---------------------------------------------------------------------------
step "permission dialogs are answered through the web API"
# ---------------------------------------------------------------------------
# The fake presents three dialogs in sequence. Answering a different option each
# time exercises every navigation distance: 'once' is already under the cursor,
# 'always' is one Down, 'reject' is two.
for pair in "1:once" "2:always" "3:reject"; do
  index=${pair%%:*}
  key=${pair##*:}
  wait_for_prompt "$CARD_ID" "request ${index} of 3"
  QUESTION=$(agent_json "$CARD_ID" 'a.get("pendingPrompt", {}).get("question", "")')
  note "dialog ${index} detected: ${QUESTION}"
  answer_prompt "$CARD_ID" "$key"
done

ANSWERS_FILE=$(smoke_opencode_state_file "$WORKTREE" answers.txt)
wait_for 30 500 "the fake opencode to record three answers" \
  bash -c "[[ \$(wc -l <'$ANSWERS_FILE' 2>/dev/null || echo 0) -eq 3 ]]"
GOT_ANSWERS=$(tr '\n' ',' <"$ANSWERS_FILE")
[[ "$GOT_ANSWERS" == "once,always,reject," ]] \
  || fail "the runtime received answers '${GOT_ANSWERS}', want 'once,always,reject,'"
note "all three options reached by TUI navigation: ${GOT_ANSWERS%,}"

# ---------------------------------------------------------------------------
step "awaiting_review tears the window down and finalizes the card"
# ---------------------------------------------------------------------------
sbdd update "$CARD_ID" --status awaiting_review >/dev/null \
  || fail "bdd update $CARD_ID --status awaiting_review failed"
smoke_wait_log "msg=awaiting_review.window_killed.*card=${CARD_ID}" \
  "daemon to kill the opencode window for $CARD_ID" 45
smoke_wait_no_window "$WIN_NAME" 45
poll_until 60 2 "card $CARD_ID to be closed by the self-test finalize path" \
  sbdd_status_is "$CARD_ID" closed
note "worker reached awaiting_review and the daemon finalized the card"

# ---------------------------------------------------------------------------
step "NEGATIVE: a pane-visible kickoff with no database turn is not ready"
# ---------------------------------------------------------------------------
# This is the regression this suite exists for. The pane-only runtime paints the
# kickoff exactly as a working one does; only the durable user turn is missing.
# If the dispatcher ever accepts that, verified delivery has silently degraded
# to unverified send-keys and this step fails.
NEG_ID=$(sbdd_create "Pane-only opencode delivery" \
  "The runtime paints the kickoff but records no database turn." 2 \
  role:programmer runtime:opencode-paneonly "$SMOKE_LABEL")
[[ -n "$NEG_ID" ]] || fail "could not create the pane-only card"
note "pane-only card: $NEG_ID"

smoke_wait_window "$NEG_ID" 60
smoke_assert_worker_cwd "$NEG_ID" "$(sbdd_field "$NEG_ID" worktree)"
NEG_WIN=$(smoke_window_for "$NEG_ID")
NEG_PANE="${LOG_DIR}/pane-${NEG_ID}.txt"
wait_for 20 500 "the kickoff to reach the pane of $NEG_WIN" \
  bash -c "tmux capture-pane -t '${TARGET_SESSION}:${NEG_WIN}' -p -S -2000 >'$NEG_PANE' 2>&1 \
           && grep -qF '$NEG_ID' '$NEG_PANE'"
note "the kickoff IS visible in the pane (dump: $NEG_PANE)"

NEG_TURNS=$(oc_user_turn_count "bdd show ${NEG_ID}")
[[ "$NEG_TURNS" == "0" ]] \
  || fail "the pane-only runtime recorded ${NEG_TURNS} database turns; the negative check cannot prove anything"
note "no user turn for $NEG_ID in the OpenCode database, as intended"

smoke_wait_log "msg=bootstrap.not_ready.*card=${NEG_ID}" \
  "the dispatcher to refuse readiness for the pane-only card $NEG_ID" 60
smoke_wait_no_window "$NEG_WIN" 45
note "pane-visible delivery was rejected: readiness requires the database turn"

# The pane-only runtime never becomes ready, so the card would otherwise churn
# through release-and-redispatch forever with max-active=1, starving every
# scenario that runs after it of the single dispatch slot.
sbdd close "$NEG_ID" >/dev/null || fail "could not close the pane-only card $NEG_ID"
note "closed pane-only card $NEG_ID to free the dispatch slot"

# ---------------------------------------------------------------------------
step "OpenCode premature stop: orcha continues the same session"
# ---------------------------------------------------------------------------
# The fake ends its first run on a normal assistant "stop" before the card is
# complete: no marker, no commit, no permission dialog - just a kickoff turn,
# a step-finish(reason=stop) part, and an immediate exit. The tmux window
# disappears with the card untouched. orcha must recognize this as recoverable
# and relaunch `opencode run --session <id>` against the very same session,
# not release the card back to the ready queue and redispatch fresh.
CONT_ID=$(sbdd_create "Exercise the opencode premature-stop continuation" \
  "Simulate a normal stop before the tool call, then verify orcha continues the same session." 2 \
  role:programmer runtime:opencode-prematurestop orcha-selftest "$SMOKE_LABEL")
[[ -n "$CONT_ID" ]] || fail "could not create the premature-stop card"
note "premature-stop card: $CONT_ID"

poll_until 30 1 "card $CONT_ID to be in_progress" \
  sbdd_status_is "$CONT_ID" in_progress
CONT_WORKTREE=$(sbdd_field "$CONT_ID" worktree)
[[ -n "$CONT_WORKTREE" ]] || fail "daemon did not persist a worktree path on $CONT_ID"

ARGV1_FILE=$(smoke_opencode_state_file "$CONT_WORKTREE" argv.json)
wait_for 30 500 "the fake opencode to archive its first-run argv" test -s "$ARGV1_FILE"
python3 - "$ARGV1_FILE" <<'PYEOF' || fail "first launch argv did not match a fresh --title launch"
import json, sys
argv = json.load(open(sys.argv[1]))
if "--session" in argv:
    print("first launch already carries --session: %r" % (argv,), file=sys.stderr)
    sys.exit(1)
if "--title" not in argv:
    print("first launch is missing --title: %r" % (argv,), file=sys.stderr)
    sys.exit(1)
PYEOF
note "first launch argv verified fresh (--title, no --session)"
# Snapshotted to a separate file, not a shell variable: the argv blob embeds
# the full kickoff prompt verbatim, backticks and all, and interpolating that
# into a bash -c command string (even single-quoted) would hand the outer
# shell backtick command substitution to run on arbitrary prompt text.
ARGV1_SNAPSHOT=$(mktemp)
cp "$ARGV1_FILE" "$ARGV1_SNAPSHOT"

wait_for 20 500 "the fake opencode database to record the first session for $CONT_ID" \
  bash -c "sqlite3 '$FAKE_OPENCODE_DB' \"select id from session where directory = '${CONT_WORKTREE}';\" | grep -q ."
SESSION1=$(oc_sql "select id from session where directory = '${CONT_WORKTREE}';")
[[ -n "$SESSION1" ]] || fail "could not resolve the first OpenCode session id for $CONT_ID"
note "first session id: $SESSION1"

wait_for 20 500 "the step-finish 'stop' part to land in the OpenCode database" \
  bash -c "sqlite3 '$FAKE_OPENCODE_DB' \"select count(*) from part where session_id = '${SESSION1}' and json_extract(data,'\\\$.type') = 'step-finish' and json_extract(data,'\\\$.reason') = 'stop';\" | grep -q '^1\$'"
note "step-finish(reason=stop) recorded for session $SESSION1"

# Acceptance 1: the first premature-stop run must leave the worktree clean and
# create no commit. Capture HEAD and assert a clean status now, before the
# continuation sync point below, so a regression that dirtied the tree or
# committed during the "stop" run is caught even though the continuation
# still succeeds afterward.
CONT_HEAD1=$(git -C "$CONT_WORKTREE" rev-parse HEAD) \
  || fail "could not read HEAD in $CONT_WORKTREE after the first premature-stop run"
CONT_STATUS1=$(git -C "$CONT_WORKTREE" status --porcelain)
[[ -z "$CONT_STATUS1" ]] \
  || fail "worktree $CONT_WORKTREE is not clean after the first premature-stop run: $CONT_STATUS1"
note "worktree $CONT_WORKTREE clean at HEAD $CONT_HEAD1 after the first premature-stop run, no commit"

# The fake exits immediately after that write - no idle, no marker, no
# permission dialog - so its window dies on its own, almost immediately, and
# without any daemon action: there is no reliable window of wall-clock time in
# which a shell loop can catch the card "mid-recovery" between the window
# dying and the continuation launching. `smoke_wait_window` alone is not a
# safe sync point here: it matches on card id only, so it can (and does)
# succeed immediately against the still-alive first-run window, long before
# the first-run window has died and reconciliation has run. The real,
# non-racy sync point is the argv.json file itself changing: the fake
# archives every accepted launch's argv to the same path, overwriting it, so
# a change in its content is proof a *second* `opencode run` invocation has
# actually been accepted - which can only happen after the first window died
# and the daemon relaunched. Only once that has happened is it meaningful to
# assert the card/worktree outcome below.
ARGV2_FILE=$(smoke_opencode_state_file "$CONT_WORKTREE" argv.json)
wait_for 45 1000 "a second opencode launch to overwrite $ARGV2_FILE" \
  bash -c '[[ -s "$1" ]] && ! cmp -s "$1" "$2"' _ "$ARGV2_FILE" "$ARGV1_SNAPSHOT"
note "second opencode launch recorded a new argv for $CONT_ID"
rm -f "$ARGV1_SNAPSHOT"

smoke_wait_window "$CONT_ID" 45
smoke_assert_worker_cwd "$CONT_ID" "$CONT_WORKTREE"
note "continuation window resolved for $CONT_ID"

# Direct, non-inferred proof that reconciliation recovered the card instead of
# releasing it: the second-launch argv change above is proof the daemon has
# already relaunched against this card, so the reconcile pass that would have
# released it has already run and completed. Assert its outcome on the card
# and worktree directly (acceptance 2 and 3), rather than only inferring
# non-abandonment from the continuation succeeding.
sbdd_status_is "$CONT_ID" in_progress \
  || fail "card $CONT_ID is not in_progress after reconciliation; want it to remain in_progress, not released to ready"
CONT_WORKTREE_POST=$(sbdd_field "$CONT_ID" worktree)
[[ "$CONT_WORKTREE_POST" == "$CONT_WORKTREE" ]] \
  || fail "card $CONT_ID worktree changed after reconciliation: was $CONT_WORKTREE, now $CONT_WORKTREE_POST"
[[ -d "$CONT_WORKTREE" ]] \
  || fail "worktree $CONT_WORKTREE no longer exists on disk after reconciliation"
note "post-reconciliation: card $CONT_ID still in_progress, worktree $CONT_WORKTREE intact"

# Re-assert the no-change/no-commit contract (acceptance 1) after the
# continuation launch: HEAD must still be the same commit captured right
# after the first run, and the tree must still be clean.
CONT_HEAD2=$(git -C "$CONT_WORKTREE" rev-parse HEAD) \
  || fail "could not read HEAD in $CONT_WORKTREE after the continuation launch"
[[ "$CONT_HEAD2" == "$CONT_HEAD1" ]] \
  || fail "worktree $CONT_WORKTREE HEAD changed after the continuation launch: was $CONT_HEAD1, now $CONT_HEAD2"
CONT_STATUS2=$(git -C "$CONT_WORKTREE" status --porcelain)
[[ -z "$CONT_STATUS2" ]] \
  || fail "worktree $CONT_WORKTREE is not clean after the continuation launch: $CONT_STATUS2"
note "worktree $CONT_WORKTREE still clean at HEAD $CONT_HEAD2 after the continuation launch, no commit"

python3 - "$ARGV2_FILE" "$SESSION1" <<'PYEOF' || fail "the second launch did not continue session $SESSION1"
import json, sys
argv = json.load(open(sys.argv[1]))
session1 = sys.argv[2]
if "--title" in argv:
    print("second launch still carries --title: %r" % (argv,), file=sys.stderr)
    sys.exit(1)
if "--session" not in argv:
    print("second launch has no --session: %r" % (argv,), file=sys.stderr)
    sys.exit(1)
got = argv[argv.index("--session") + 1]
if got != session1:
    print("second launch continues session %r, want %r" % (got, session1), file=sys.stderr)
    sys.exit(1)
PYEOF
note "second launch argv verified: --session $SESSION1, no --title"

SESSION_ROWS=$(oc_sql "select count(*) from session where id = '${SESSION1}';")
[[ "$SESSION_ROWS" == "1" ]] \
  || fail "session $SESSION1 has $SESSION_ROWS rows in the OpenCode database, want exactly 1 (no duplicate session)"
note "the continued session was not duplicated in the OpenCode database"

wait_for 45 1000 "the continuation to record its marker turn in $HISTORY_DB" \
  bash -c "sqlite3 '$HISTORY_DB' \"select count(*) from messages where card_id = '${CONT_ID}' and role = 'assistant' and rendered_text like '%${CONT_MARKER}%';\" | grep -q '^1\$'"
note "continuation reached verified readiness and ingested its marker turn"

USER_TURNS=$(history_sql "select count(*) from messages where card_id = '${CONT_ID}' and role = 'user';")
[[ "$USER_TURNS" == "2" ]] \
  || fail "card $CONT_ID has $USER_TURNS ingested user turns, want 2 (first kickoff + continuation prompt), no duplicates"
FINISH_TURNS=$(history_sql "select count(*) from messages where card_id = '${CONT_ID}' and role = 'turn_finish';")
[[ "$FINISH_TURNS" == "1" ]] \
  || fail "card $CONT_ID has $FINISH_TURNS ingested turn_finish events, want exactly 1"
note "conversation carries both runs' turns with no duplication: 2 user turns, 1 turn_finish event"

card_notes_contain "$CONT_ID" "no live window and no recoverable work" \
  && fail "card $CONT_ID carries the release-and-abandon note; the continuation regressed to release + fresh dispatch"
note "no release-and-abandon note on $CONT_ID"

# The continuation run idles (mode premature-stop behaves like `ready` once it
# has --session on argv), so its window is stable and safe to name now.
WIN2=$(smoke_window_for "$CONT_ID")
[[ -n "$WIN2" ]] || fail "no continuation window resolved for $CONT_ID"
note "continuation window: $WIN2"

sbdd update "$CONT_ID" --status awaiting_review >/dev/null \
  || fail "bdd update $CONT_ID --status awaiting_review failed"
smoke_wait_log "msg=awaiting_review.window_killed.*card=${CONT_ID}" \
  "daemon to kill the opencode window for $CONT_ID" 45
smoke_wait_no_window "$WIN2" 45
poll_until 60 2 "card $CONT_ID to be closed by the self-test finalize path" \
  sbdd_status_is "$CONT_ID" closed
note "continued card reached awaiting_review and the daemon finalized it"

# ---------------------------------------------------------------------------
printf '\nOPENCODE SMOKE OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
