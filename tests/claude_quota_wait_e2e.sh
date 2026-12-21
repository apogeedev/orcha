#!/usr/bin/env bash
# End-to-end regression test for Claude's usage-limit (/rate-limit-options)
# menu (bdd orcha-zgnc2r, covering the behavior added by orcha-3bonlk).
#
# WHY: when a Claude worker stops on its usage limit, the pane shows a
# numbered menu that looks like a tool-permission prompt. orcha must treat it
# as "waiting for quota": show a quota banner instead of "Tool permission",
# keep the worker's window, session and card claim, and send exactly one
# "go on" once usage drops below 100%. A later change to pane classification,
# supervision or the dashboard that brings the old behavior back fails here.
#
# WHAT IT RUNS: an isolated orcha daemon (private /tmp project, bdd workspace,
# tmux server and home directory; never the live daemon) whose Claude panes
# are a fake `claude` (tests/testdata/fake_claude_quota/claude) that paints
# the menu and logs every keystroke it receives. No real account is used.
#
# TEST SEAMS WITHOUT TOUCHING PRODUCTION CODE. The daemon reads Claude
# usage from a hardcoded endpoint (cached for 2 minutes), its stuck threshold
# is a 10-minute constant and it continues a limit only once it is 5 minutes
# old, with no config or environment override.
# The harness builds its OWN copy of the daemon with `go build -overlay`,
# swapping in patched copies of internal/webapi/usage.go,
# internal/dispatch/dispatch.go and internal/dispatch/quota_wait.go generated
# under /tmp: the usage endpoint points at a local mock, the usage cache TTL is
# 1s, the stuck threshold is 6s and the minimum limit age is 1s.
# Nothing in the repository is modified, and the build fails loudly if the
# patched constants are no longer found.
#
# SCENARIOS (assertion numbers follow the card):
#   Worker     1. the conversation shows the 429 runtime_error
#              2. /api/agents: status "quota", no pendingPrompt, usageLimit
#                 provider "claude"
#              3. /agent/<card>: agent-usage-limit-banner, no "Tool permission"
#              4. window still alive after the stuck threshold, card still
#                 in_progress with the same assignee, nothing sent to the pane
#              5. usage drops to 99%: exactly one "go on" arrives, and no
#                 second one over several more supervision passes
#   Negative   a genuine permission menu with rate-limit text in scrollback:
#              status "input", a pendingPrompt, "Tool permission" banner
#   Director   a session on the menu: no permission banner, Continue disabled
#              at 100% and enabled below it; clicking it sends Escape and then
#              exactly one "go on"
#
# Requirements: bdd, tmux, git, curl, python3, go, node, and the Playwright
# install in tools/browser-tests (npm install && npm run install-browsers).
#
# Run: bash tests/claude_quota_wait_e2e.sh
#
# Environment overrides:
#   KEEP   set to 1 to skip teardown (useful for debugging)

set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"
# shellcheck source=lib/director_plan_approval.sh
source "${REPO_ROOT}/tests/lib/director_plan_approval.sh"

KEEP=${KEEP:-0}
LLAMA_URL=${LLAMA_URL:-http://127.0.0.1:8083}
PLAYWRIGHT_BIN="${REPO_ROOT}/tools/browser-tests/node_modules/.bin/playwright"
REAL_HOME=$HOME
STUCK_THRESHOLD_S=6
POLL_INTERVAL=2s

# The test controls its own environment: nothing from the caller's agent
# session may leak into the daemon.
unset BDD_WORKSPACE ORCHA_WEB_ADDR
for v in $(compgen -e | grep -E '^CLAUDE' || true); do unset "$v"; done

smoke_init quota

MOCK_PID=""
smoke_cleanup_always() {
  if [[ -n "$MOCK_PID" ]]; then
    kill "$MOCK_PID" 2>/dev/null || true
    wait "$MOCK_PID" 2>/dev/null || true
  fi
}
smoke_cleanup_extra() {
  tmux -S "$SMOKE_TMUX_SOCKET" kill-server 2>/dev/null || true
  if tmux -S "$SMOKE_TMUX_SOCKET" list-sessions >/dev/null 2>&1; then
    printf 'FAIL: tmux sessions survived teardown on %s\n' "$SMOKE_TMUX_SOCKET" >&2
    (( ec != 0 )) || ec=1
  fi
  if env -u TMUX_TMPDIR tmux has-session -t "=${TARGET_SESSION}" >/dev/null 2>&1; then
    printf 'FAIL: tmux session %s leaked onto the default tmux server\n' "$TARGET_SESSION" >&2
    (( ec != 0 )) || ec=1
  fi
  rm -rf "${FAKE_HOME:-/nonexistent-orcha-quota}" 2>/dev/null || true
}
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git curl python3 go node
[[ -x "$PLAYWRIGHT_BIN" ]] \
  || fail "Playwright not installed; run 'npm install && npm run install-browsers' in tools/browser-tests"

FAKE_DIR="${LOG_DIR}/fakebin"
FAKE_HOME="${LOG_DIR}/home"
INPUT_DIR="${LOG_DIR}/input"
USAGE_FILE="${LOG_DIR}/usage.json"
MOCK_LOG="${LOG_DIR}/usage-mock.log"
mkdir -p "$FAKE_DIR" "$FAKE_HOME/.claude" "$INPUT_DIR"

# ---------------------------------------------------------------------------
step "build orcha with a mocked usage endpoint and a short stuck threshold (go build -overlay)"
# ---------------------------------------------------------------------------
MOCK_PORT=$(pa_free_port)
ORCHA_BIN="${LOG_DIR}/orcha"
python3 - "$REPO_ROOT" "${LOG_DIR}/overlay" "$MOCK_PORT" "$STUCK_THRESHOLD_S" <<'PY' || fail "could not generate the overlay patches"
import json, os, re, sys
repo, out, port, stuck = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4]
patches = {
    "internal/webapi/usage.go": [
        (r'usageEndpoint(\s*)= "https://api\.anthropic\.com/api/oauth/usage"',
         'usageEndpoint\\1= "http://127.0.0.1:%s/api/oauth/usage"' % port),
        (r'DefaultUsageTTL = 2 \* time\.Minute', 'DefaultUsageTTL = 1 * time.Second'),
    ],
    "internal/dispatch/dispatch.go": [
        (r'DefaultStuckThreshold = 10 \* time\.Minute',
         'DefaultStuckThreshold = %s * time.Second' % stuck),
    ],
    "internal/dispatch/quota_wait.go": [
        (r'quotaContinueMinAge = 5 \* time\.Minute', 'quotaContinueMinAge = 1 * time.Second'),
    ],
}
replace = {}
os.makedirs(out, exist_ok=True)
for rel, subs in patches.items():
    src = os.path.join(repo, rel)
    text = open(src).read()
    for pattern, repl in subs:
        text, n = re.subn(pattern, repl, text)
        if n != 1:
            sys.exit("overlay: %r matched %d times in %s (the constant moved; update this harness)" % (pattern, n, rel))
    dst = os.path.join(out, rel.replace("/", "_"))
    open(dst, "w").write(text)
    replace[src] = dst
json.dump({"Replace": replace}, open(os.path.join(out, "overlay.json"), "w"))
PY
(cd "$REPO_ROOT" && go build -overlay "${LOG_DIR}/overlay/overlay.json" -o "$ORCHA_BIN" ./cmd/orcha) \
  || fail "go build with the overlay failed"
note "built $ORCHA_BIN (usage -> 127.0.0.1:${MOCK_PORT}, stuck threshold ${STUCK_THRESHOLD_S}s, usage TTL 1s, minimum limit age 1s)"

# ---------------------------------------------------------------------------
step "start the mocked Claude usage endpoint"
# ---------------------------------------------------------------------------
set_usage() { # set_usage <five-hour-pct> <seven-day-pct>
  printf '{"five_hour":{"utilization":%s},"seven_day":{"utilization":%s}}' "$1" "$2" >"${USAGE_FILE}.tmp"
  mv "${USAGE_FILE}.tmp" "$USAGE_FILE"
}
set_usage 100 40
python3 - "$MOCK_PORT" "$USAGE_FILE" >"$MOCK_LOG" 2>&1 <<'PY' &
import http.server, sys
port, path = int(sys.argv[1]), sys.argv[2]
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        body = open(path, "rb").read()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
        sys.stderr.write("usage request %s\n" % body.decode())
        sys.stderr.flush()
    def log_message(self, *a):
        pass
http.server.ThreadingHTTPServer(("127.0.0.1", port), H).serve_forever()
PY
MOCK_PID=$!
wait_for 10 200 "the usage mock to answer" curl -fsS -m 2 "http://127.0.0.1:${MOCK_PORT}/api/oauth/usage"
note "usage mock pid $MOCK_PID: 5h=100 7d=40"

# ---------------------------------------------------------------------------
step "bootstrap the isolated project, fake claude and private home"
# ---------------------------------------------------------------------------
cp "${REPO_ROOT}/tests/testdata/fake_claude_quota/claude" "${FAKE_DIR}/claude"
chmod +x "${FAKE_DIR}/claude"
# Fake OAuth credentials. When this file exists the daemon never consults the
# macOS keychain, so the real account is never read.
printf '{"claudeAiOauth":{"accessToken":"fake-token"}}' >"${FAKE_HOME}/.claude/.credentials.json"
chmod 600 "${FAKE_HOME}/.claude/.credentials.json"
mkdir -p "${FAKE_DIR}/zdotdir"
printf 'export PATH="%s"\n' "${FAKE_DIR}:${PATH}" >"${FAKE_DIR}/zdotdir/.zshenv"
printf 'export PATH="%s"\n' "${FAKE_DIR}:${PATH}" >"${FAKE_DIR}/zdotdir/.zprofile"

smoke_orcha_init
smoke_role_rune programmer "[role] Programmer — quota smoke" "Role rune for the quota-wait e2e test."
smoke_conventions_rune "Throwaway conventions for the quota-wait e2e test."
smoke_write_config 3 "$(cat <<YAML
agents:
  - name: claude
    envs:
      PATH: ${FAKE_DIR}:${PATH}
      ZDOTDIR: ${FAKE_DIR}/zdotdir
      BASH_ENV: /dev/null
      FAKE_CLAUDE_LOG_DIR: ${INPUT_DIR}
  - name: claude-director
YAML
)" "$POLL_INTERVAL"

# Everything the daemon spawns from here on runs with the private home (fake
# credentials, transcripts under the fake ~/.claude) and the fake claude first
# on PATH. Director sessions never consult agent envs, so they need these in
# the daemon's own environment.
export HOME="$FAKE_HOME"
export PATH="${FAKE_DIR}:${PATH}"
export FAKE_CLAUDE_LOG_DIR="$INPUT_DIR"

# ---------------------------------------------------------------------------
step "start the daemon"
# ---------------------------------------------------------------------------
smoke_start_daemon --web-addr "127.0.0.1:$(pa_free_port)"

api_get() { curl -fsS -m 10 "${API_BASE}$1"; }
agent_json() { # agent_json <card-id> — the /api/agents entry for a card
  api_get /api/agents | python3 -c '
import json, sys
for a in json.load(sys.stdin):
    if a.get("card_id") == sys.argv[1] or a.get("issueId") == sys.argv[1]:
        print(json.dumps(a)); break
' "$1"
}
agent_field() { # agent_field <card-id> <python expr over a>
  local j
  j=$(agent_json "$1")
  [[ -n "$j" ]] || return 1
  python3 -c 'import json,sys; a=json.loads(sys.argv[1]); print(eval(sys.argv[2]))' "$j" "$2"
}
agent_status_is() { [[ "$(agent_field "$1" 'a.get("status")' 2>/dev/null)" == "$2" ]]; }

# input_stats <log-basename> — "<go-on count> <escape count> <first-escape-before-first-go-on>"
# read from the fake claude's per-pane input log, after the kickoff.
input_stats() {
  python3 - "${INPUT_DIR}/$1.input.log" <<'PY'
import json, sys
try:
    rows = [json.loads(l) for l in open(sys.argv[1]) if l.strip()]
except FileNotFoundError:
    print("0 0 yes"); sys.exit()
inputs = [r["data"] for r in rows if r["event"] == "input"]
stream = "".join(inputs)
esc = sum(1 for d in inputs if d == "\x1b")
first_esc = next((i for i, d in enumerate(inputs) if d == "\x1b"), None)
first_go = next((i for i, d in enumerate(inputs) if "go on" in d), None)
ordered = "yes" if first_go is None or (first_esc is not None and first_esc < first_go) else "no"
print(stream.count("go on"), esc, ordered)
PY
}
input_count() { # input_count <log-basename> — number of non-kickoff input chunks
  python3 - "${INPUT_DIR}/$1.input.log" <<'PY'
import json, sys
try:
    rows = [json.loads(l) for l in open(sys.argv[1]) if l.strip()]
except FileNotFoundError:
    print(0); sys.exit()
print(sum(1 for r in rows if r["event"] == "input"))
PY
}

diagnose() {
  printf '\n--- diagnosis: %s ---\n' "$1" >&2
  printf '\n--- /api/agents ---\n%s\n' "$(api_get /api/agents 2>&1)" >&2
  for w in $(tmux list-windows -t "=$TARGET_SESSION" -F '#{window_id}' 2>/dev/null); do
    printf '\n--- pane %s ---\n%s\n' "$w" "$(tmux capture-pane -p -t "$w" 2>&1)" >&2
  done
  printf '\n--- input logs ---\n' >&2
  for f in "$INPUT_DIR"/*.input.log; do [[ -f "$f" ]] && { printf '%s:\n' "${f##*/}"; cat "$f"; } >&2; done
  printf '\n--- daemon log (tail) ---\n' >&2; tail -40 "$DAEMON_LOG" >&2
  printf '\n--- usage mock log ---\n' >&2; tail -5 "$MOCK_LOG" >&2
}
# try_poll <timeout-sec> <poll-sec> <cmd...> — like poll_until, but returns
# non-zero on timeout instead of failing, so callers can print a diagnosis.
try_poll() {
  local timeout_s=$1 poll_s=$2; shift 2
  local deadline=$(( $(date +%s) + timeout_s ))
  while (( $(date +%s) < deadline )); do
    if "$@" >/dev/null 2>&1; then return 0; fi
    sleep "$poll_s"
  done
  return 1
}
check() { # check <description> <cmd...> — assert, or diagnose and fail
  local what=$1; shift
  if ! "$@"; then diagnose "$what"; fail "$what"; fi
  note "OK: $what"
}

# ---------------------------------------------------------------------------
step "create the Director session on the usage-limit menu"
# ---------------------------------------------------------------------------
DIRECTOR_LABEL="quota-director-${TS}"
BODY=$(python3 -c 'import json,sys; print(json.dumps({"agent_name":"claude-director","plan_mode":False,"label":sys.argv[1],"prompt":"FAKE_MODE=menu"}))' "$DIRECTOR_LABEL")
SESSION_ID=$(curl -fsS -m 60 -X POST -H 'Content-Type: application/json' -d "$BODY" \
  "${API_BASE}/api/director/sessions" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])') \
  || { tail -30 "$DAEMON_LOG" >&2; fail "could not create the Director session"; }
DIRECTOR_LOG=$(basename "$(pa_resolved_dir "$PROJECT_DIR")")
note "director session: $SESSION_ID"

# ---------------------------------------------------------------------------
step "create the worker card (usage-limit menu) and the negative card (permission menu)"
# ---------------------------------------------------------------------------
WORKER_ID=$(sbdd_create "Quota wait probe" "Worker stopped on the usage limit (fake claude shows the usage-limit menu)." 2 role:programmer runtime:claude)
PERM_ID=$(sbdd_create "Permission probe" "Worker on a genuine permission menu (the fake claude picks it from the card name)." 2 role:programmer runtime:claude)
[[ -n "$WORKER_ID" && -n "$PERM_ID" ]] || fail "could not create the probe cards"
note "worker card: $WORKER_ID  permission card: $PERM_ID"
smoke_wait_window "$WORKER_ID" 60
smoke_wait_window "$PERM_ID" 60
WORKER_WINDOW=$(smoke_window_for "$WORKER_ID")
WORKER_TREE=$(sbdd_field "$WORKER_ID" worktree)
[[ -n "$WORKER_TREE" ]] || fail "no worktree recorded on $WORKER_ID"
WORKER_LOG=$(basename "$(pa_resolved_dir "$WORKER_TREE")")
PERM_LOG=$(basename "$(pa_resolved_dir "$(sbdd_field "$PERM_ID" worktree)")")
WORKER_ASSIGNEE=$(sbdd_field "$WORKER_ID" assignee)
note "worker window: $WORKER_WINDOW  assignee: ${WORKER_ASSIGNEE:-<none>}"

# ---------------------------------------------------------------------------
step "worker 1: the conversation shows the 429 runtime_error"
# ---------------------------------------------------------------------------
has_429() {
  api_get "/api/conversation/${WORKER_ID}/messages" | python3 -c '
import json, sys
def walk(o):
    if isinstance(o, dict):
        yield o
        for v in o.values(): yield from walk(v)
    elif isinstance(o, list):
        for v in o: yield from walk(v)
for d in walk(json.load(sys.stdin)):
    if d.get("role") == "runtime_error" or d.get("type") == "runtime_error":
        blob = json.dumps(d)
        if "429" in blob and "rate_limit" in blob: sys.exit(0)
sys.exit(1)'
}
try_poll 45 2 has_429 \
  || { diagnose "no 429 runtime_error in the conversation"; fail "worker 1: no 429 runtime_error in the conversation"; }
note "OK: conversation shows the 429 rate_limit runtime_error"

# ---------------------------------------------------------------------------
step "worker 2: /api/agents reports status quota, no pendingPrompt, usageLimit.provider claude"
# ---------------------------------------------------------------------------
try_poll 30 2 agent_status_is "$WORKER_ID" quota \
  || { diagnose "worker never reached status quota"; fail "worker 2: status never became quota"; }
check "no pendingPrompt on the quota worker" \
  test "$(agent_field "$WORKER_ID" '"pendingPrompt" in a')" = "False"
check "usageLimit.provider is claude" \
  test "$(agent_field "$WORKER_ID" 'a.get("usageLimit",{}).get("provider")')" = "claude"

# ---------------------------------------------------------------------------
step "negative: a permission menu with rate-limit scrollback stays input + pendingPrompt"
# ---------------------------------------------------------------------------
try_poll 30 2 agent_status_is "$PERM_ID" input \
  || { diagnose "permission worker never reached status input"; fail "negative: status never became input"; }
check "permission worker has a pendingPrompt" \
  test "$(agent_field "$PERM_ID" '"pendingPrompt" in a')" = "True"
check "permission worker has no usageLimit" \
  test "$(agent_field "$PERM_ID" '"usageLimit" in a')" = "False"

# ---------------------------------------------------------------------------
step "browser: quota banner (no Tool permission) and the permission banner"
# ---------------------------------------------------------------------------
run_spec() { # run_spec <grep-pattern>
  (cd "${REPO_ROOT}/tools/browser-tests" && HOME="$REAL_HOME" \
    ORCHA_WEB_URL="$API_BASE" QUOTA_WORKER_CARD="$WORKER_ID" QUOTA_PERMISSION_CARD="$PERM_ID" \
    QUOTA_DIRECTOR_LABEL="$DIRECTOR_LABEL" \
    node "$PLAYWRIGHT_BIN" test tests/claude-quota-wait.spec.js --grep "$1")
}
run_spec "worker on the usage-limit menu" || { diagnose "worker quota banner"; fail "worker 3: quota banner / Tool permission assertion failed"; }
note "OK: agent-usage-limit-banner shown and no Tool permission"
run_spec "genuine permission menu" || { diagnose "permission banner"; fail "negative: Tool permission banner assertion failed"; }
note "OK: Tool permission banner shown for the permission menu"
run_spec "director at the limit" || { diagnose "director at the limit"; fail "director: banner / disabled Continue assertion failed"; }
note "OK: director shows no permission banner, Continue disabled at 100%"

# ---------------------------------------------------------------------------
step "worker 4: window, claim and assignee survive past the stuck threshold with usage at 100%"
# ---------------------------------------------------------------------------
BASE_INPUTS=$(input_count "$WORKER_LOG")
# Several threshold lengths and many supervision passes (poll interval 2s).
sleep $(( STUCK_THRESHOLD_S * 3 ))
check "the worker window is still alive" test -n "$(smoke_window_for "$WORKER_ID")"
check "the worker window is the same one" test "$(smoke_window_for "$WORKER_ID")" = "$WORKER_WINDOW"
check "the card is still in_progress" sbdd_status_is "$WORKER_ID" in_progress
check "the card has the same assignee" test "$(sbdd_field "$WORKER_ID" assignee)" = "$WORKER_ASSIGNEE"
check "the worker is still waiting for quota" agent_status_is "$WORKER_ID" quota
check "nothing was sent to the pane while usage was at 100%" test "$(input_count "$WORKER_LOG")" = "$BASE_INPUTS"
# (The daemon also sends the Director periodic Shift-Tab keys; only Escape and
# text count here.)
check "the director got no Escape or go on while usage was at 100%" test "$(input_stats "$DIRECTOR_LOG" | cut -d' ' -f1-2)" = "0 0"

# ---------------------------------------------------------------------------
step "worker 5: usage drops to 99% -> exactly one \"go on\", and no second one"
# ---------------------------------------------------------------------------
set_usage 99 40
go_on_arrived() { [[ "$(input_stats "$WORKER_LOG" | cut -d' ' -f1)" -ge 1 ]]; }
try_poll 45 1 go_on_arrived \
  || { diagnose "no go on reached the worker pane"; fail "worker 5: no \"go on\" arrived after usage dropped to 99%"; }
# Several more supervision passes (poll interval 2s): a duplicate would show up.
sleep $(( STUCK_THRESHOLD_S * 2 + 4 ))
check "exactly one go on reached the worker pane" test "$(input_stats "$WORKER_LOG" | cut -d' ' -f1)" = "1"
check "the usage-limit menu was closed with Escape before it" test "$(input_stats "$WORKER_LOG" | cut -d' ' -f3)" = "yes"
check "the permission worker got no Escape or go on" test "$(input_stats "$PERM_LOG" | cut -d' ' -f1-2)" = "0 0"

# ---------------------------------------------------------------------------
step "director: Continue enabled below 100%; clicking sends Escape then exactly one go on"
# ---------------------------------------------------------------------------
run_spec "director below the limit" || { diagnose "director continue"; fail "director: Continue was not enabled below 100% or the click failed"; }
director_continued() { [[ "$(input_stats "$DIRECTOR_LOG" | cut -d' ' -f1)" -ge 1 ]]; }
try_poll 30 1 director_continued \
  || { diagnose "no go on reached the director pane"; fail "director: clicking Continue never delivered \"go on\""; }
sleep 6
STATS=$(input_stats "$DIRECTOR_LOG")
check "the director pane received exactly one go on" test "$(cut -d' ' -f1 <<<"$STATS")" = "1"
check "the director pane received Escape" test "$(cut -d' ' -f2 <<<"$STATS")" -ge 1
check "the director's Escape came before its go on" test "$(cut -d' ' -f3 <<<"$STATS")" = "yes"

printf '\nCLAUDE QUOTA WAIT E2E OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
