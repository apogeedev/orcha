#!/usr/bin/env bash
# End-to-end smoke test for the OpenCode dispatcher path.
#
# Hermetic by construction: it drives a *fake* opencode CLI (tests/fakeopencode,
# built as a binary literally named `opencode`) whose XDG directories, and so
# its SQLite database, are inside the throwaway instance. No opencode install, no
# network, no credentials, and the real OpenCode database, config and service are
# never touched. Everything runs against an isolated instance created under /tmp
# with its own bdd workspace and its own tmux session, never the live daemon and
# never the real repo workspace.
#
# What it exercises:
#   1. The fake itself refuses the OpenCode 1.x flags, `db path` and endpoints,
#      so passing the rest means that orcha speaks 2.x.
#   2. A `agent:opencode` card is claimed and dispatched into an agent window.
#   3. The persistent worker contract of OpenCode 2.x: a private `serve` process
#      for the life of the worker, authenticated session creation titled with
#      the correlation ID, the TUI attached to that server in `--auto`, and one
#      prompt sent only after the composer is up.
#   4. The kickoff is present as a user turn in the OpenCode database itself,
#      asserted by querying that database rather than by reading the pane.
#   5. Readiness completes, which for OpenCode means the dispatcher verified that
#      durable user turn, not that a pane looked alive.
#   6. The conversation reaches the ingestion/history path and the dashboard API.
#   7. A permission dialog is presented and answered through the web API, with
#      all three options (once / always / reject) reached by TUI navigation.
#   8. The card reaches awaiting_review, the window is torn down, and the
#      self-test finalize path closes it.
#   9. NEGATIVE CHECK: a runtime whose kickoff is visible in the pane but absent
#      from the database is NOT accepted as ready. This is the regression guard
#      against a silent fallback to unverified send-keys delivery.
#  10. A run that stops before the card is complete continues in its session.
#  11. Killing a worker's tmux window also ends its server process.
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

# oc_user_turn_count <needle> — how many user messages contain needle.
#
# This is the assertion the whole smoke exists for: kickoff delivery is proven
# from OpenCode's own durable store, never from pane text.
oc_user_turn_count() {
  local needle=$1
  oc_sql "select count(*) from session_message
          where type = 'user' and json_extract(data, '\$.text') like '%${needle}%';"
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

# worktree_persisted <card-id> — exit 0 once the card records a worktree path.
worktree_persisted() {
  local path
  path=$(sbdd_field "$1" worktree) && [[ -n "$path" && "$path" != "None" ]]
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
# reports a pending prompt whose request contains the needle.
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

# record_count <file> — how many records the fake appended to a state file.
record_count() { if [[ -f "$1" ]]; then wc -l <"$1" | tr -d ' '; else echo 0; fi; }

# has_records <file> <n> — exit 0 once the file holds at least n records.
has_records() { (( $(record_count "$1") >= $2 )); }

# opencode_pids <invocations-file> [serve] — the process IDs of the recorded
# opencode processes, or only those of the servers.
opencode_pids() {
  python3 - "$1" "${2:-}" <<'PYEOF'
import json, sys
for line in open(sys.argv[1]):
    record = json.loads(line)
    if sys.argv[2] in ("", record["argv"][0]):
        print(record["pid"])
PYEOF
}

# all_exited <pid>... — exit 0 once none of the processes exists.
all_exited() {
  local pid
  for pid in "$@"; do
    if kill -0 "$pid" 2>/dev/null; then return 1; fi
  done
}

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git python3 sqlite3 curl
smoke_build_orcha
smoke_write_fake_opencode "${LOG_DIR}/opencode"

# ---------------------------------------------------------------------------
step "the fake refuses the OpenCode 1.x contract"
# ---------------------------------------------------------------------------
python3 - "${FAKE_OPENCODE_DIR}/opencode" "$LOG_DIR" <<'PYEOF' || fail "the fake opencode does not enforce the 2.x contract"
import base64, json, os, subprocess, sys, urllib.error, urllib.request

binary, scratch = sys.argv[1:]
cwd = os.path.realpath(scratch)
env = {"PATH": os.environ["PATH"], "HOME": scratch, "PWD": cwd,
       "XDG_DATA_HOME": os.path.join(scratch, "contract-data"),
       "ORCHA_FAKE_OPENCODE_MODE": "ready"}

def opencode(*args, **extra):
    return subprocess.run([binary, *args], env={**env, **extra}, cwd=cwd, timeout=10,
                          stdin=subprocess.DEVNULL, capture_output=True, text=True)

serve = ["serve", "--hostname", "127.0.0.1", "--port", "0"]
url = "http://127.0.0.1:1"
for args in (["db", "path"], serve + ["--no-mdns"], serve[:1],
             ["--hostname", "127.0.0.1", "--port", "4096", "--no-mdns", "--auto", "--session", "ses_x"],
             ["--server", url, "--auto", "--session", "ses_x", "--model", "a/b"],
             ["--auto", "--session", "ses_x"]):
    result = opencode(*args, OPENCODE_PASSWORD="x")
    if result.returncode == 0 or "unexpected argv" not in result.stderr:
        sys.exit("argv %r was not refused: %r" % (args, result))
if "contains OPENCODE_PASSWORD" not in opencode(*serve, OPENCODE_PASSWORD="x").stderr:
    sys.exit("a server password in the environment was not refused")
path = opencode("debug", "paths", "db").stdout.strip()
if path != os.path.join(env["XDG_DATA_HOME"], "opencode", "opencode.db"):
    sys.exit("debug paths db reported %r" % path)

server = subprocess.Popen([binary, *serve], env=env, cwd=cwd, stdout=subprocess.PIPE, text=True)
try:
    base = server.stdout.readline().strip().removeprefix("server listening on ")
    password = server.stdout.readline().strip().removeprefix("server password ")

    def request(method, path, body=None, password=password):
        req = urllib.request.Request(base + path, method=method,
                                     data=None if body is None else json.dumps(body).encode())
        token = base64.b64encode(("opencode:" + password).encode()).decode()
        req.add_header("Authorization", "Basic " + token)
        req.add_header("Content-Type", "application/json")
        try:
            with urllib.request.urlopen(req, timeout=10) as resp:
                return resp.status, resp.read()
        except urllib.error.HTTPError as err:
            return err.code, err.read()

    def want(status, *args, **kwargs):
        got, body = request(*args, **kwargs)
        if got != status:
            sys.exit("%r returned HTTP %d %r, want %d" % (args, got, body, status))
        return body

    want(401, "GET", "/api/info", password="wrong")
    while request("GET", "/api/info")[0] == 503:
        pass
    new = {"title": "contract", "location": {"directory": cwd}}
    session = json.loads(want(200, "POST", "/api/session", new))["data"]["id"]
    api = "/api/session/" + session
    model = {"providerID": "a", "id": "b"}
    want(204, "POST", api + "/model", {"model": model})
    # OpenCode 1.x endpoints.
    want(405, "POST", "/session", {"title": "contract"})
    want(405, "POST", "/session/" + session + "/prompt_async", {"parts": [{"type": "text", "text": "x"}]})
    want(405, "POST", api + "/prompt_async", {"text": "x"})
    # Bodies and queries that are not 2.x.
    want(400, "POST", "/api/session", {"title": "contract"})
    want(400, "POST", "/api/session?directory=" + cwd, new)
    want(400, "POST", api + "/model", model)
    want(400, "POST", api + "/prompt", {"parts": [{"type": "text", "text": "x"}]})
    want(404, "POST", "/api/session/ses_unknown/prompt", {"text": "x"})
    # No TUI is attached.
    want(409, "POST", api + "/prompt", {"text": "x"})
finally:
    server.terminate()
    server.wait(timeout=10)
PYEOF
note "1.x flags, 'db path', 1.x endpoints and malformed 2.x requests are refused"

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR"
# ---------------------------------------------------------------------------
# The LLM endpoint is pointed at a closed port: this suite must never reach a
# classifier, and every fixture must specify a role.
smoke_orcha_init --llama-url "http://127.0.0.1:1"

smoke_role_rune programmer "[role] Programmer — opencode smoke — Go implementation" \
  "Role rune for programmer work in the opencode smoke test."
smoke_conventions_rune "Throwaway conventions for the opencode smoke test."

# Four opencode agents share one fake binary and one database, differing only
# in the fake's mode: `opencode` records the kickoff durably and asks for
# permissions, `opencode-ready` only does the former, `opencode-paneonly`
# paints the kickoff to the pane and writes nothing (to prove that pane-visible
# delivery is never accepted on its own), and `opencode-prematurestop` ends its
# first run on a normal "stop" before the card is complete, to exercise the
# continuation path.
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
$(smoke_fake_opencode_agent_yaml opencode-ready ready)
$(smoke_fake_opencode_agent_yaml opencode-paneonly pane-only)
$(smoke_fake_opencode_agent_yaml opencode-prematurestop premature-stop "$CONT_MARKER")
YAML
note "config written: $CONFIG_PATH"

# ---------------------------------------------------------------------------
step "start 'orcha daemon' in detached tmux session $DAEMON_SESSION"
# ---------------------------------------------------------------------------
smoke_start_daemon

# ---------------------------------------------------------------------------
step "an agent:opencode card is claimed and dispatched"
# ---------------------------------------------------------------------------
# orcha-selftest makes awaiting_review finalize without a review round, so the
# lifecycle completes without a second (claude) fake runtime for the reviewer.
CARD_ID=$(sbdd_create "Exercise the opencode dispatcher" \
  "Launch under the fake opencode runtime and idle." 2 \
  role:programmer agent:opencode orcha-selftest "$SMOKE_LABEL")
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
step "the launch matches the persistent OpenCode worker contract"
# ---------------------------------------------------------------------------
# The fake refuses any other argv or API shape, so reaching a recorded prompt
# already means the contract held. The records additionally pin the values.
INVOCATIONS=$(smoke_opencode_state_file "$WORKTREE" invocations.jsonl)
SESSIONS=$(smoke_opencode_state_file "$WORKTREE" sessions.jsonl)
PROMPTS=$(smoke_opencode_state_file "$WORKTREE" prompts.jsonl)
wait_for 30 500 "the fake opencode to accept the kickoff prompt" has_records "$PROMPTS" 1

python3 - "$INVOCATIONS" "$SESSIONS" "$PROMPTS" "$CARD_ID" <<'PYEOF' || fail "launch does not match the OpenCode worker contract"
import json, os, sys

load = lambda path: [json.loads(line) for line in open(path)]
invocations, sessions, prompts = (load(p) for p in sys.argv[1:4])
card = sys.argv[4]

def check(ok, what):
    if not ok:
        sys.exit("%s: invocations=%r sessions=%r" % (what, invocations, sessions))

check(len(invocations) == 2, "want one server and one TUI")
serve, tui = invocations
check(serve["argv"][0] == "serve", "first process is not the server")
check(len(sessions) == 1, "want exactly one created session")
session = sessions[0]
# The correlation ID is the session-binding key: it must identify this card.
check(session["title"].startswith("orcha-%s-" % card), "title does not identify the card")
check(session["model"] == {"providerID": "openrouter", "id": "z-ai/glm-5.3-flash", "variant": "high"},
      "wrong session model")
argv = tui["argv"]
check("--auto" in argv, "TUI is not in auto mode")
check(argv[argv.index("--session") + 1] == session["id"], "TUI opened another session")
check(len(prompts) == 1 and prompts[0]["session"] == session["id"], "want one kickoff on that session")
text = prompts[0]["text"]
check(("bdd show %s" % card) in text, "kickoff does not carry the card brief")
# The server runs the turn, so it must live as long as the worker.
for process in invocations:
    try:
        os.kill(process["pid"], 0)
    except ProcessLookupError:
        sys.exit("%r exited while the worker is running" % process["argv"])
print("contract OK: title=%s kickoff=%d bytes" % (session["title"], len(text)))
PYEOF
note "worker contract verified from $FAKE_OPENCODE_STATE_DIR"

has_records "$(smoke_opencode_state_file "$WORKTREE" probes.jsonl)" 1 \
  || fail "orcha did not ask 'opencode debug paths db' for the database location"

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
# 'always' is one Right, 'reject' is two.
for pair in "1:once" "2:always" "3:reject"; do
  index=${pair%%:*}
  key=${pair##*:}
  wait_for_prompt "$CARD_ID" "fake-tool-${index}.sh"
  QUESTION=$(agent_json "$CARD_ID" '"%(question)s: %(context)s" % a["pendingPrompt"]')
  [[ "$QUESTION" == "Permission required: \$ ./scripts/fake-tool-${index}.sh" ]] \
    || fail "dialog ${index} was read as '${QUESTION}'"
  note "dialog ${index} detected: ${QUESTION}"
  answer_prompt "$CARD_ID" "$key"
done

ANSWERS_FILE=$(smoke_opencode_state_file "$WORKTREE" answers.jsonl)
wait_for 30 500 "the fake opencode to record three answers" has_records "$ANSWERS_FILE" 3
GOT_ANSWERS=$(python3 -c 'import json,sys; print(",".join("%(dialog)d:%(key)s" % json.loads(l) for l in open(sys.argv[1])))' "$ANSWERS_FILE")
[[ "$GOT_ANSWERS" == "1:once,2:always,3:reject" ]] \
  || fail "the runtime received answers '${GOT_ANSWERS}', want '1:once,2:always,3:reject'"
note "all three options reached by TUI navigation: ${GOT_ANSWERS}"

# ---------------------------------------------------------------------------
step "awaiting_review tears the window down and finalizes the card"
# ---------------------------------------------------------------------------
sbdd update "$CARD_ID" --status awaiting_review >/dev/null \
  || fail "bdd update $CARD_ID --status awaiting_review failed"
smoke_wait_log "msg=awaiting_review.window_killed.*card=${CARD_ID}" \
  "daemon to kill the opencode window for $CARD_ID" 45
smoke_wait_no_window "$WIN_NAME" 45
wait_for 10 200 "the OpenCode processes of $CARD_ID to exit" \
  all_exited $(opencode_pids "$INVOCATIONS")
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
  role:programmer agent:opencode-paneonly "$SMOKE_LABEL")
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
# an assistant message with finish "stop", and an exit. The tmux window
# disappears with the card untouched. orcha must recognize this as recoverable
# and reopen the TUI with `--session <id>` on the very same session,
# not release the card back to the ready queue and redispatch fresh.
CONT_ID=$(sbdd_create "Exercise the opencode premature-stop continuation" \
  "Simulate a normal stop before the tool call, then verify orcha continues the same session." 2 \
  role:programmer agent:opencode-prematurestop orcha-selftest "$SMOKE_LABEL")
[[ -n "$CONT_ID" ]] || fail "could not create the premature-stop card"
note "premature-stop card: $CONT_ID"

# The daemon claims (in_progress) before it creates and persists the worktree,
# so wait for the path itself. Do not wait for the window instead: the first
# run's pane exits almost immediately and can be gone before a poll sees it.
if ! (wait_for 30 200 "a persisted worktree path on $CONT_ID" worktree_persisted "$CONT_ID"); then
  sbdd show "$CONT_ID" >&2 || true
  tail -n 40 "$DAEMON_LOG" >&2 || true
  fail "daemon did not persist a worktree path on $CONT_ID (card and daemon log above; rerun with KEEP=1 to keep $DAEMON_LOG)"
fi
CONT_WORKTREE=$(sbdd_field "$CONT_ID" worktree)

CONT_INVOCATIONS=$(smoke_opencode_state_file "$CONT_WORKTREE" invocations.jsonl)
CONT_SESSIONS=$(smoke_opencode_state_file "$CONT_WORKTREE" sessions.jsonl)
CONT_MODELS=$(smoke_opencode_state_file "$CONT_WORKTREE" models.jsonl)
CONT_PROMPTS=$(smoke_opencode_state_file "$CONT_WORKTREE" prompts.jsonl)
wait_for 30 500 "the first kickoff prompt of $CONT_ID" has_records "$CONT_PROMPTS" 1

wait_for 20 500 "the fake opencode database to record the first session for $CONT_ID" \
  bash -c "sqlite3 '$FAKE_OPENCODE_DB' \"select id from session_v2 where directory = '${CONT_WORKTREE}';\" | grep -q ."
SESSION1=$(oc_sql "select id from session_v2 where directory = '${CONT_WORKTREE}';")
[[ -n "$SESSION1" ]] || fail "could not resolve the first OpenCode session id for $CONT_ID"
note "first session id: $SESSION1"

wait_for 20 500 "the assistant message with finish 'stop' to land in the OpenCode database" \
  bash -c "sqlite3 '$FAKE_OPENCODE_DB' \"select count(*) from session_message where session_id = '${SESSION1}' and type = 'assistant' and json_extract(data,'\\\$.finish') = 'stop';\" | grep -q '^1\$'"
note "finish 'stop' recorded for session $SESSION1"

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

# The TUI exits shortly after that write - no idle, no marker, no permission
# dialog - so its window dies without any daemon action. `smoke_wait_window`
# alone is not a safe sync point: it matches on card id only and can succeed
# against the still-alive first-run window. A second prompt record is
# proof that a new TUI was launched and handed the continuation, which can only
# happen after the first window died and the daemon relaunched.
wait_for 45 1000 "a continuation prompt for $CONT_ID" has_records "$CONT_PROMPTS" 2
note "the fake recorded a second prompt for $CONT_ID"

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

python3 - "$CONT_INVOCATIONS" "$CONT_SESSIONS" "$CONT_MODELS" "$CONT_PROMPTS" "$SESSION1" <<'PYEOF' || fail "the second launch did not continue session $SESSION1"
import json, sys

load = lambda path: [json.loads(line) for line in open(path)]
invocations, sessions, models, prompts = (load(p) for p in sys.argv[1:5])
session1 = sys.argv[5]

def check(ok, what):
    if not ok:
        sys.exit("%s: invocations=%r sessions=%r" % (what, invocations, sessions))

kinds = ["serve" if i["argv"][0] == "serve" else "tui" for i in invocations]
# Each run has its own server, but a resume creates no new session.
check(kinds == ["serve", "tui"] * 2, "unexpected process sequence")
check([s["id"] for s in sessions] == [session1], "want only the original session")
for invocation in invocations[1::2]:
    argv = invocation["argv"]
    check(argv[argv.index("--session") + 1] == session1, "TUI opened another session")
check([p["session"] for p in prompts] == [session1, session1], "prompts left the session")
check(prompts[0]["text"] != prompts[1]["text"], "the kickoff was replayed instead of a continuation prompt")
check(models == [{"session": session1, "model": sessions[0]["model"]}], "model or variant changed: %r" % models)
PYEOF
note "continuation verified: new server, TUI and prompt on $SESSION1, no new session"

SESSION_ROWS=$(oc_sql "select count(*) from session_v2 where id = '${SESSION1}';")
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
[[ "$FINISH_TURNS" == "2" ]] \
  || fail "card $CONT_ID has $FINISH_TURNS ingested turn_finish events, want 2 (one per run)"
note "conversation carries both runs' turns with no duplication: 2 user turns, 2 turn_finish events"

card_notes_contain "$CONT_ID" "no live window and no recoverable work" \
  && fail "card $CONT_ID carries the release-and-abandon note; the continuation regressed to release + fresh dispatch"
note "no release-and-abandon note on $CONT_ID"

# The continuation run idles (mode premature-stop behaves like `ready` once the
# session already has a turn), so its window is stable and safe to name now.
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
step "killing a worker's tmux window ends its OpenCode server"
# ---------------------------------------------------------------------------
# The server runs the turn, so one that outlives its window would keep an agent
# working on the card unseen, next to the worker that replaces it.
KILL_ID=$(sbdd_create "Lose the opencode window" \
  "Idle until the tmux window is killed." 2 \
  role:programmer agent:opencode-ready orcha-selftest "$SMOKE_LABEL")
[[ -n "$KILL_ID" ]] || fail "could not create the window-kill card"
poll_until 60 1 "a persisted worktree path on $KILL_ID" worktree_persisted "$KILL_ID"
KILL_WORKTREE=$(sbdd_field "$KILL_ID" worktree)
KILL_INVOCATIONS=$(smoke_opencode_state_file "$KILL_WORKTREE" invocations.jsonl)
KILL_PROMPTS=$(smoke_opencode_state_file "$KILL_WORKTREE" prompts.jsonl)
wait_for 30 500 "the kickoff prompt of $KILL_ID" has_records "$KILL_PROMPTS" 1
wait_for 30 500 "the finished turn of $KILL_ID in $HISTORY_DB" \
  bash -c "sqlite3 '$HISTORY_DB' \"select count(*) from messages where card_id = '${KILL_ID}' and role = 'turn_finish';\" | grep -q '^1\$'"

KILL_PIDS=$(opencode_pids "$KILL_INVOCATIONS")
SERVER_PID=$(opencode_pids "$KILL_INVOCATIONS" serve)
[[ "$SERVER_PID" =~ ^[0-9]+$ ]] || fail "want one server process for $KILL_ID, got '$SERVER_PID'"
kill -0 "$SERVER_PID" 2>/dev/null || fail "server $SERVER_PID of $KILL_ID exited before its window was killed"
tmux kill-window -t "${TARGET_SESSION}:=$(smoke_window_for "$KILL_ID")" \
  || fail "could not kill the window of $KILL_ID"
wait_for 10 200 "server $SERVER_PID and the TUI of $KILL_ID to exit with their window" \
  all_exited $KILL_PIDS
note "server $SERVER_PID exited with its window"

# The daemon replaces the lost worker. Let it finish, so that the check below
# covers every server of the run.
wait_for 45 500 "a replacement worker for $KILL_ID" has_records "$KILL_PROMPTS" 2
smoke_wait_window "$KILL_ID" 30
KILL_WIN=$(smoke_window_for "$KILL_ID")
sbdd update "$KILL_ID" --status awaiting_review >/dev/null \
  || fail "bdd update $KILL_ID --status awaiting_review failed"
smoke_wait_no_window "$KILL_WIN" 45

# ---------------------------------------------------------------------------
step "no OpenCode process is left and no request was refused"
# ---------------------------------------------------------------------------
ALL_PIDS=$(for f in "$FAKE_OPENCODE_STATE_DIR"/*.invocations.jsonl; do opencode_pids "$f"; done)
wait_for 10 200 "all recorded OpenCode processes to exit" all_exited $ALL_PIDS
note "$(wc -w <<<"$ALL_PIDS" | tr -d ' ') recorded OpenCode processes, all gone"
smoke_assert_opencode_contract

# ---------------------------------------------------------------------------
printf '\nOPENCODE SMOKE OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
