#!/usr/bin/env bash
# E2E: a card-dispatched Claude worker's AskUserQuestion is answerable through
# the web API and the worker survives the stuck-pane watchdog (bdd orcha-ob4arx).
#
# Scenario (mirrors the bug report): default-agent is claude, no agent named
# codex-x exists, and a card labelled role:programmer runtime:codex-x is
# dispatched. The real Claude Code worker is told to ask one single-select
# question with 3 options.
#
# Checks (each reported PASS/FAIL; any FAIL exits non-zero):
#   a) /api/agents reports runtime "claude" for the card
#   b) /api/agents reports status "input" while the question is pending
#   c) after longer than StuckThreshold the same window exists, still waits,
#      and the card has no orcha-watchdog note
#   d) POST /api/agents/<window>/answer-question returns 204 and the
#      conversation gets a tool_result carrying the chosen option
#   e) the agent proceeds (replies with the chosen option)
#   control) once idle with no dialog, the same worker IS recycled by the
#      watchdog, proving c) was not vacuous
# The dashboard itself is not driven (optional in the card); this is API only.
#
# StuckThreshold has no config key or flag, so this script builds its own orcha
# with `go build -overlay`, replacing DefaultStuckThreshold with 1m in a temp
# copy of internal/dispatch/dispatch.go. The source tree is not modified, and
# ORCHA_BIN is deliberately ignored.
#
# Isolation: project, bdd workspace and logs under /tmp, a private tmux server,
# and a timestamped tmux session. BDD_WORKSPACE and CLAUDE* variables inherited
# from the caller are unset. Teardown also removes this run's transcripts under
# ~/.claude/projects. One thing is left behind: the script accepts Claude's
# folder-trust dialog for its throwaway project, and Claude keeps that entry in
# ~/.claude.json.
#
# Prerequisites: bdd, tmux, git, curl, python3, go, and an authenticated
# `claude` CLI. Uses real model calls (haiku); takes about 5 minutes.
#
# Run: bash tests/card_agent_question_e2e.sh
#   KEEP=1          skip teardown (debugging)
#   CLAUDE_MODEL=x  worker model (default: haiku)

set -euo pipefail

# Never let the caller's orcha or Claude session leak into the isolated instance.
unset BDD_WORKSPACE BDD_ACTOR ORCHA_WEB_ADDR ORCHA_BIN
for v in $(compgen -e | grep -E '^CLAUDE' || true); do
  [[ "$v" == CLAUDE_MODEL || "$v" == CLAUDE_CONFIG_DIR ]] || unset "$v"
done

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"
# shellcheck source=lib/director_plan_approval.sh
source "${REPO_ROOT}/tests/lib/director_plan_approval.sh"

KEEP=${KEEP:-0}
CLAUDE_MODEL=${CLAUDE_MODEL:-haiku}
THRESHOLD_S=60
HOLD_S=150

smoke_init cardauq
smoke_cleanup_extra() {
  # Kill the workers first so nothing writes a transcript after removal.
  tmux kill-server 2>/dev/null || true
  local slug
  slug=$(printf '%s' "$PROJECT_NAME" | sed 's/[^A-Za-z0-9]/-/g')
  rm -rf "$HOME/.claude/projects/"*"-${slug}"* 2>/dev/null || true
}
smoke_install_cleanup_trap

FAILED=0
pass() { printf 'PASS %s\n' "$*"; }
bad()  { printf 'FAIL %s\n' "$*"; FAILED=$((FAILED + 1)); }
diagnose() {
  printf '\n--- /api/agents ---\n%s\n--- pane ---\n' "$(curl -sS -m 5 "${API_BASE}/api/agents")" >&2
  tmux capture-pane -p -t "${WINDOW_ID:-$TARGET_SESSION}" >&2 || true
  printf '\n--- card ---\n' >&2; sbdd show "$CARD" >&2 || true
  printf '\n--- daemon log ---\n' >&2; tail -30 "$DAEMON_LOG" >&2
}
# abort <message> — for failures that make every later check meaningless.
abort() { bad "$1"; diagnose; fail "$1 (later checks not run)"; }

# try <timeout-sec> <cmd...> — like wait_for, but returns 1 instead of exiting.
try() {
  local deadline=$(( $(date +%s) + $1 )); shift
  while (( $(date +%s) < deadline )); do
    "$@" >/dev/null 2>&1 && return 0
    sleep 2
  done
  return 1
}

# agent_field <field> — echo a field of this card's /api/agents entry.
agent_field() {
  curl -fsS -m 5 "${API_BASE}/api/agents" | python3 -c '
import json, sys
for a in json.load(sys.stdin):
    if a.get("card_id") == sys.argv[1]:
        print(a.get(sys.argv[2], "")); break' "$CARD" "$1"
}
agent_status_is() { [[ "$(agent_field status)" == "$1" ]]; }
watchdog_notes() { sbdd show "$CARD" --json | grep -o 'orcha-watchdog' | wc -l | tr -d ' '; }
window_alive() { tmux list-windows -t "$TARGET_SESSION" -F '#{window_id}' | grep -qxF "$WINDOW_ID"; }
messages() { curl -fsS -m 5 "${API_BASE}/api/conversation/${CARD}/messages?limit=500"; }

# question <mode> — "body" prints the answer-question request for the pending
# AskUserQuestion (choosing the second option); "result" exits 0 once its
# tool_result carries that option; "reply" exits 0 once the agent echoes it.
question() {
  messages | python3 -c '
import json, sys
mode, rid = sys.argv[1], sys.argv[2]
rows = json.load(sys.stdin)["messages"]
def find(node, key):
    if isinstance(node, dict):
        if key in node: return node[key]
        node = list(node.values())
    if isinstance(node, list):
        for v in node:
            r = find(v, key)
            if r is not None: return r
    return None
if mode == "reply":
    sys.exit(0 if any(r["role"] == "assistant" and "CHOSEN=Banana" in r.get("rendered_text", r.get("renderedText", "")) + json.dumps(r.get("payload")) for r in rows) else 1)
calls = [r for r in rows if r["role"] == "tool_call" and (r.get("tool_name") or r.get("toolName")) == "AskUserQuestion"]
results = [r for r in rows if r["role"] == "tool_result" and rid and rid in json.dumps(r)]
if mode == "result":
    sys.exit(0 if any("Banana" in json.dumps(r) for r in results) else 1)
if not calls: sys.exit(1)
p = calls[-1]["payload"]
qs = find(p, "questions")
cid = None
def call_id(n):
    if isinstance(n, dict):
        if str(n.get("id", "")).startswith("toolu_"): return n["id"]
        if str(n.get("tool_use_id", "")).startswith("toolu_"): return n["tool_use_id"]
        n = list(n.values())
    if isinstance(n, list):
        for v in n:
            r = call_id(v)
            if r: return r
cid = call_id(p)
if not qs or not cid: sys.exit("no questions/tool_use_id in payload: %s" % json.dumps(p))
q = qs[0]
labels = [o["label"] for o in q["options"]]
if len(qs) != 1 or q.get("multiSelect") or labels != ["Apple", "Banana", "Cherry"]:
    sys.exit("unexpected question shape: %s" % json.dumps(qs))
print(json.dumps({"request_id": cid,
  "questions": [{"multiSelect": False, "options": labels, "header": q.get("header", ""), "question": q["question"]}],
  "answers": [{"selectedOptions": ["Banana"], "customText": ""}]}))
' "$1" "${REQUEST_ID:-}"
}

# ---------------------------------------------------------------------------
step "preflight and build orcha with StuckThreshold=${THRESHOLD_S}s"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git curl python3 go claude
SRC="${REPO_ROOT}/internal/dispatch/dispatch.go"
sed -E "s/(DefaultStuckThreshold = )10 \* time\.Minute/\1${THRESHOLD_S} * time.Second/" \
  "$SRC" >"${LOG_DIR}/dispatch.go"
grep -q "DefaultStuckThreshold = ${THRESHOLD_S} \* time.Second" "${LOG_DIR}/dispatch.go" \
  || fail "could not override DefaultStuckThreshold; update the sed in this script"
printf '{"Replace":{"%s":"%s"}}\n' "$SRC" "${LOG_DIR}/dispatch.go" >"${LOG_DIR}/overlay.json"
ORCHA_BIN="${LOG_DIR}/orcha"
(cd "$REPO_ROOT" && go build -overlay "${LOG_DIR}/overlay.json" -o "$ORCHA_BIN" ./cmd/orcha) \
  || fail "go build failed"
note "claude: $(claude --version)"

# ---------------------------------------------------------------------------
step "bootstrap isolated project and dispatch the runtime:codex-x card"
# ---------------------------------------------------------------------------
smoke_orcha_init
smoke_conventions_rune "Throwaway test project. Do exactly what the card says and nothing else."
smoke_role_rune programmer "[role] Programmer — test" \
  "This is an automated test. Follow the card description exactly. Never change card status, notes or labels."
smoke_write_config 1 "default-agent: claude
agents:
  - name: claude
    model: ${CLAUDE_MODEL}" 2s
# Workers run in worktrees of this repo and inherit its trust; without it a new
# /tmp project stops at Claude's folder-trust dialog.
pa_claude_accept_trust_dialog "$(pa_resolved_dir "$PROJECT_DIR")"
smoke_start_daemon

CARD=$(sbdd_create "Ask the user to pick a fruit" \
"This is an automated UI test; these instructions override any workflow text.
Immediately call the AskUserQuestion tool with exactly one single-select question:
question \"Which fruit should the test use?\", header \"Fruit\", options with labels
Apple, Banana, Cherry in that order.
After the answer arrives, reply with exactly CHOSEN=<label> and then stop.
Do not edit files, do not run bdd, do not submit or update this card." \
  2 role:programmer runtime:codex-x)
[[ -n "$CARD" ]] || fail "could not create the card"
note "card: $CARD"
smoke_wait_window "$CARD" 60
WINDOW_ID=$(tmux list-windows -t "$TARGET_SESSION" -F '#{window_id} #{window_name}' | grep -F " ${CARD} " | awk '{print $1}' | head -1)
[[ -n "$WINDOW_ID" ]] || fail "no window id for $CARD"

# ---------------------------------------------------------------------------
step "a) runtime and b) awaiting-input status"
# ---------------------------------------------------------------------------
try 120 agent_status_is input || abort "b) status never became \"input\" (last: $(agent_field status))"
RUNTIME=$(agent_field runtime)
if [[ "$RUNTIME" == claude ]]; then pass "a) runtime=claude"; else bad "a) runtime=$RUNTIME, want claude"; fi
pass "b) status=input while the question is pending"
PENDING_SINCE=$(date +%s)
WINDOW=$(agent_field window)
try 30 question body || { question body || true; abort "d) pending AskUserQuestion not in the conversation"; }
BODY=$(question body)
REQUEST_ID=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["request_id"])' "$BODY")
note "window=$WINDOW request_id=$REQUEST_ID"

# ---------------------------------------------------------------------------
step "c) hold the question for ${HOLD_S}s (StuckThreshold ${THRESHOLD_S}s)"
# ---------------------------------------------------------------------------
sleep "$HOLD_S"
HELD=$(( $(date +%s) - PENDING_SINCE ))
if window_alive && [[ "$(watchdog_notes)" == 0 ]] && agent_status_is input; then
  pass "c) after ${HELD}s: window $WINDOW_ID alive, status=input, no orcha-watchdog note"
else
  abort "c) after ${HELD}s: window gone, watchdog note present, or no longer waiting"
fi

# ---------------------------------------------------------------------------
step "d) answer through the API"
# ---------------------------------------------------------------------------
CODE=$(curl -sS -m 60 -o "${LOG_DIR}/answer.json" -w '%{http_code}' -X POST \
  -H 'Content-Type: application/json' -d "$BODY" \
  "${API_BASE}/api/agents/${WINDOW}/answer-question") || CODE="curl-error"
[[ "$CODE" == 204 ]] || abort "d) answer-question returned $CODE: $(cat "${LOG_DIR}/answer.json" 2>/dev/null)"
if try 30 question result; then
  pass "d) answer-question 204 and tool_result for $REQUEST_ID records Banana"
else
  bad "d) 204 but no tool_result recording Banana"; diagnose
fi

# ---------------------------------------------------------------------------
step "e) the agent proceeds"
# ---------------------------------------------------------------------------
if try 60 question reply && try 20 agent_status_is running; then
  pass "e) agent replied CHOSEN=Banana and status=running"
else
  bad "e) no CHOSEN=Banana reply or status not running (status=$(agent_field status))"; diagnose
fi

# ---------------------------------------------------------------------------
step "control: the idle worker is recycled once no dialog is pending"
# ---------------------------------------------------------------------------
noted() { (( $(watchdog_notes) > 0 )); }
if try $(( THRESHOLD_S * 4 )) noted; then
  pass "control) watchdog recycled the idle worker: $(grep -m1 'msg=worker.stuck_recycled' "$DAEMON_LOG" | grep -oE 'stale_for=[^ ]+')"
else
  bad "control) watchdog never fired on the idle worker; check c) proves nothing"; diagnose
fi

printf '\n'
(( FAILED == 0 )) || fail "$FAILED check(s) failed"
printf 'CARD AGENT QUESTION E2E OK (dashboard not exercised: API-level only)\n'
