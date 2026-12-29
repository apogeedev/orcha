# shellcheck shell=bash
#
# Shared bootstrap helpers for the orcha 2.0 smoke tests.
#
# Every smoke script in tests/ and scripts/ sources this file. It encodes the
# one hard rule the suite must never break: *validation always runs against an
# isolated orcha instance created under /tmp, with its own bdd workspace, its
# own git repo, and its own tmux server*. Nothing here ever touches the
# live daemon, the real repo workspace, or the developer's `.bdd` database.
#
# 2.0 facts the helpers encode (see docs/WORKFLOW.md):
#   - bdd is the tracker, and a sqlite file at `.bdd/bdd.sqlite` is the whole
#     durable store. `bdd --json` emits a bare object (show/create) or a bare
#     array (list/ready/search) — output is never wrapped in an envelope — and
#     `--silent` prints just the new ID on create.
#   - `awaiting_review` is a built-in bdd status; no custom status registration.
#   - Roles are runes (`role/<tag>`, kind `role`), never cards.
#   - The `role:` label selects the role, and `agent:` overrides the agent.
#
# Usage:
#   source "$(dirname "${BASH_SOURCE[0]}")/lib/orcha_smoke.sh"
#   smoke_init dirsess          # sets TS/PROJECT_*/LOG_DIR/... globals
#   smoke_install_cleanup_trap
#   smoke_require tmux git python3
#   smoke_build_orcha
#   smoke_orcha_init
#   ...
#
# Globals a sourcing script may set before calling smoke_init:
#   KEEP=1        skip teardown (leave project dir, logs, and tmux server)
#   ORCHA_BIN     path to a pre-built orcha binary (default: built from source)
#   BDD_CLI       tracker CLI to drive (default: bdd)

# Sourced files must not enable errexit for the caller; the caller owns that.

# BDD_CLI is the single place the tracker CLI is named. Scripts that need to
# assert against the pre-2.0 CLI derive its name from this value rather than
# spelling it, so the suite contains no reference to the retired tooling.
BDD_CLI=${BDD_CLI:-bdd}

# ---------------------------------------------------------------------------
# Output helpers
# ---------------------------------------------------------------------------

STEP=0
step() { STEP=$((STEP + 1)); printf '\n=== [step %d] %s ===\n' "$STEP" "$1"; }
note() { printf '  · %s\n' "$*"; }
fail() { printf '\nFAIL at step %d: %s\n' "$STEP" "$*" >&2; exit 1; }
skip() { printf '\nSKIP: %s\n' "$*"; exit 0; }

# smoke_require <cmd>... — fail unless every command is on PATH.
smoke_require() {
  local name
  for name in "$@"; do
    command -v "$name" >/dev/null 2>&1 \
      || fail "required command not found on PATH: $name"
  done
}

# wait_for <timeout-sec> <poll-ms> <what> <cmd...> — poll cmd until it exits 0.
wait_for() {
  local timeout_s=$1 poll_ms=$2 what=$3; shift 3
  local deadline=$(( $(date +%s) + timeout_s ))
  while (( $(date +%s) < deadline )); do
    if "$@" >/dev/null 2>&1; then return 0; fi
    python3 -c "import time; time.sleep(${poll_ms}/1000.0)" 2>/dev/null || sleep 1
  done
  fail "timed out after ${timeout_s}s waiting for: $what"
}

# poll_until <timeout-sec> <poll-sec> <what> <cmd...> — second-resolution wait.
poll_until() {
  local timeout_s=$1 poll_s=$2 what=$3; shift 3
  wait_for "$timeout_s" "$(( poll_s * 1000 ))" "$what" "$@"
}

# ---------------------------------------------------------------------------
# Isolated instance layout
# ---------------------------------------------------------------------------

# smoke_init <slug> — allocate an isolated instance under /tmp.
#
# Sets: TS, PROJECT_NAME, BDD_NAME, PROJECT_DIR, LOG_DIR, DAEMON_LOG,
#       DAEMON_SESSION, TARGET_SESSION, CONFIG_PATH, WORKTREE_ROOT,
#       SMOKE_TMUX_DIR, SMOKE_TMUX_SOCKET.
#
# PROJECT_NAME (and therefore the tmux session the daemon manages) carries the
# slug and a timestamp, so a smoke run can never collide with the live daemon's
# session or with a concurrent run of the same script.
#
# BDD_NAME is deliberately short (just "orcha-<slug>"), unlike PROJECT_NAME.
# It is passed to `orcha init --name` and becomes the bdd workspace's card-ID
# prefix (projectdb.Prefix, capped at 32 chars but not deduplicated — each
# smoke run gets its own throwaway bdd.sqlite, so the prefix has no need to be
# unique). Using the long, timestamp-laden PROJECT_NAME for this instead would
# produce card IDs ~40 chars long, well past what fits in an 80-char tmux
# window name alongside a role tag and a review-title prefix — silently
# defeating any assertion that depends on a card ID surviving window-name
# truncation (e.g. the orcha-ufuft6 regression check in tests/smoke.sh).
smoke_init() {
  local slug=$1
  [[ -n "$slug" ]] || fail "smoke_init: slug is required"

  TS=$(date +%Y%m%d-%H%M%S)-$$
  PROJECT_NAME="orcha_${slug}_${TS//-/_}"
  BDD_NAME="orcha-${slug}"
  PROJECT_DIR="/tmp/${PROJECT_NAME}"
  LOG_DIR="/tmp/orcha-${slug}-logs-${TS}"
  DAEMON_LOG="${LOG_DIR}/daemon.log"
  DAEMON_SESSION="orcha-${slug}-driver-${TS}"
  TARGET_SESSION="${PROJECT_NAME}"
  CONFIG_PATH="${PROJECT_DIR}/.orcha/config.yaml"
  # gitworktree.defaultRootDir: <parent-of-project>/.orcha/worktrees/<project>.
  WORKTREE_ROOT="/tmp/.orcha/worktrees/${PROJECT_NAME}"

  mkdir -p "$LOG_DIR"

  # Keep the socket path short for platforms with small UNIX socket limits.
  # The daemon and the harness both invoke plain tmux, including from panes
  # and child shells. Give all of them the same private default socket.
  SMOKE_TMUX_DIR=$(mktemp -d /tmp/orcha-tmux.XXXXXX) \
    || fail "could not allocate a private tmux socket directory"
  SMOKE_TMUX_SOCKET="$SMOKE_TMUX_DIR/tmux-$(id -u)/default"
  export TMUX_TMPDIR="$SMOKE_TMUX_DIR"
  unset TMUX TMUX_PANE
  DAEMON_PID=""

  # Identify smoke-run mutations in the throwaway workspace's audit trail.
  export BDD_ACTOR="${BDD_ACTOR:-orcha-smoke}"

  note "isolated instance: project=$PROJECT_DIR tmux=$TARGET_SESSION socket_dir=$SMOKE_TMUX_DIR logs=$LOG_DIR"
}

# Start with an empty config. A fixture session keeps the server alive during
# daemon restarts and lets tmux distinguish a missing target from no sessions.
# Safe to call again: a script that needs a pane before the daemon starts calls
# this first, so no bare tmux command starts the server with the user's config.
smoke_start_tmux() {
  tmux -S "$SMOKE_TMUX_SOCKET" has-session -t =smoke-server 2>/dev/null && return 0
  mkdir -m 700 -p "${SMOKE_TMUX_SOCKET%/*}" \
    || fail "could not create the tmux socket directory for $SMOKE_TMUX_SOCKET"
  tmux -S "$SMOKE_TMUX_SOCKET" -f /dev/null \
    new-session -d -s smoke-server -c /tmp 'exec tail -f /dev/null' \
    || fail "could not start the private tmux server in $SMOKE_TMUX_DIR"
}

# smoke_cleanup — EXIT trap body. Preserves the caller's exit code.
#
# A script with extra teardown should define smoke_cleanup_extra(). Teardown
# that must run even with KEEP=1 (e.g. stopping background helpers) goes in
# smoke_cleanup_always().
smoke_cleanup() {
  local ec=$?
  if declare -F smoke_cleanup_always >/dev/null 2>&1; then
    smoke_cleanup_always || true
  fi
  if [[ "${KEEP:-0}" == "1" ]]; then
    note "KEEP=1: leaving $PROJECT_DIR, $LOG_DIR, and the private tmux server in place"
    note "  inspect tmux with: tmux -S $SMOKE_TMUX_SOCKET list-sessions"
    note "  daemon log: $DAEMON_LOG"
    exit "$ec"
  fi

  note "cleanup: stopping daemon and private tmux server, removing temp state"
  if declare -F smoke_cleanup_extra >/dev/null 2>&1; then
    smoke_cleanup_extra || true
  fi
  if [[ -n "${DAEMON_PID:-}" ]]; then
    kill "$DAEMON_PID" 2>/dev/null || true
    wait "$DAEMON_PID" 2>/dev/null || true
  fi
  tmux -S "$SMOKE_TMUX_SOCKET" kill-server 2>/dev/null || true
  rm -rf "$SMOKE_TMUX_DIR" 2>/dev/null || true
  # Worktrees live outside PROJECT_DIR; remove them explicitly.
  rm -rf "${WORKTREE_ROOT:-/nonexistent}" 2>/dev/null || true
  rm -rf "${PROJECT_DIR:-/nonexistent}" "${LOG_DIR:-/nonexistent}" 2>/dev/null || true
  exit "$ec"
}

# smoke_install_cleanup_trap registers cleanup before the caller creates any
# resources. Signal handlers exit through the EXIT handler so the cleanup path
# is identical for success, assertion failures, and interrupts.
smoke_install_cleanup_trap() {
  trap smoke_cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
}

# ---------------------------------------------------------------------------
# Building and bootstrapping
# ---------------------------------------------------------------------------

# smoke_build_orcha — set ORCHA_BIN, building from REPO_ROOT when unset.
smoke_build_orcha() {
  [[ -n "${REPO_ROOT:-}" ]] || fail "smoke_build_orcha: REPO_ROOT is not set"
  if [[ -n "${ORCHA_BIN:-}" ]]; then
    note "using pre-built orcha: $ORCHA_BIN"
    return 0
  fi
  ORCHA_BIN="${LOG_DIR}/orcha"
  (cd "$REPO_ROOT" && go build -o "$ORCHA_BIN" ./cmd/orcha) \
    || fail "go build ./cmd/orcha failed"
  note "built orcha: $ORCHA_BIN"
}

# smoke_orcha_init [extra orcha-init flags...] — create the isolated project.
#
# Runs `orcha init` (which writes .orcha/config.yaml, .orcha/.gitignore and
# initializes the bdd workspace at .bdd/bdd.sqlite) and bootstraps the git repo
# the dispatcher's worktree manager requires.
smoke_orcha_init() {
  mkdir -p "$PROJECT_DIR"
  ( cd "$PROJECT_DIR" && "$ORCHA_BIN" init \
      --name "$BDD_NAME" \
      --llama-url "${LLAMA_URL:-http://127.0.0.1:8083}" \
      "$@" ) >"${LOG_DIR}/init.log" 2>&1 \
    || { cat "${LOG_DIR}/init.log" >&2; fail "orcha init failed"; }

  [[ -f "$CONFIG_PATH" ]] || fail "orcha init did not write $CONFIG_PATH"
  [[ -f "${PROJECT_DIR}/.bdd/bdd.sqlite" ]] \
    || fail "orcha init did not create the bdd workspace at .bdd/bdd.sqlite"

  # The bdd workspace is runtime state whose SQLite WAL/SHM files come and go
  # while the daemon works. Untracked, they make the primary checkout dirty and
  # the daemon refuses to start.
  printf '.bdd/\n' >"${PROJECT_DIR}/.gitignore"

  # gitworktree.Acquire/MergeBack need a repo with at least one commit on the
  # primary branch before the daemon can create worker worktrees.
  ( cd "$PROJECT_DIR" \
      && git init -q \
      && git -c user.email=smoke@test -c user.name=smoke \
           commit --allow-empty -q -m "smoke: bootstrap" ) \
    || fail "git bootstrap failed in $PROJECT_DIR"
  note "orcha init OK (bdd workspace + git repo ready)"
}

# smoke_commit [message] — commit everything in the isolated project.
#
# The daemon refuses to start against a dirty primary checkout.
smoke_commit() {
  local msg=${1:-"smoke: checkpoint"}
  ( cd "$PROJECT_DIR" \
      && git add -A \
      && git -c user.email=smoke@test -c user.name=smoke \
           commit -q -m "$msg" 2>/dev/null ) || true
}

# ---------------------------------------------------------------------------
# bdd helpers — always scoped to the isolated workspace
# ---------------------------------------------------------------------------

# sbdd <args...> — run the tracker CLI against the isolated workspace.
sbdd() { "$BDD_CLI" -C "$PROJECT_DIR" "$@"; }

# sbdd_create <title> <description> [priority] [label...] — echo the new ID.
sbdd_create() {
  local title=$1 description=$2 priority=${3:-2}
  (( $# > 3 )) && shift 3 || shift $#
  local args=(create --title "$title" --description "$description"
              --type task --priority "$priority")
  local label
  for label in "$@"; do
    args+=(--label "$label")
  done
  sbdd "${args[@]}" --silent | tr -d '[:space:]'
}

# sbdd_field <id> <json-field> — echo one top-level field of `bdd show --json`.
sbdd_field() {
  sbdd show "$1" --json \
    | python3 -c 'import json,sys; print(json.load(sys.stdin).get(sys.argv[1], ""))' "$2"
}

# sbdd_status <id> — echo the card's status.
sbdd_status() { sbdd_field "$1" status; }

# sbdd_status_is <id> <status> — exit 0 when the card is in that status.
# Written for poll_until/wait_for, which need a plain command to retry.
sbdd_status_is() { [[ "$(sbdd_status "$1")" == "$2" ]]; }

# sbdd_field_empty <id> <json-field> — exit 0 when the field is empty or null.
sbdd_field_empty() {
  local value
  value=$(sbdd_field "$1" "$2")
  [[ -z "$value" || "$value" == "None" ]]
}

# sbdd_has_label <id> <label> — exit 0 when the card carries the label.
sbdd_has_label() {
  sbdd show "$1" --json \
    | python3 -c 'import json,sys; sys.exit(0 if sys.argv[1] in json.load(sys.stdin).get("labels",[]) else 1)' "$2"
}

# sbdd_review_card <impl-id> — echo the daemon-created review card ID, if any.
#
# Review linkage is the `review-of:<impl-id>` label, never title prose.
sbdd_review_card() {
  sbdd list --label "review-of:$1" --all --json \
    | python3 -c 'import json,sys; cards=json.load(sys.stdin); print(cards[0]["id"] if cards else "")'
}

# smoke_role_rune <tag> <title> <body> — create/update the role/<tag> rune.
#
# The daemon's role discoverer lists runes of kind "role"; the tag is derived
# from the "[role] <Name> — ..." title shape.
smoke_role_rune() {
  local tag=$1 title=$2 body=$3
  sbdd rune set "role/${tag}" --kind role --title "$title" --body "$body" --silent \
    >/dev/null || fail "rune set role/${tag} failed"
}

# smoke_conventions_rune [body] — create/update the conventions/main rune.
#
# bdd requires the rune kind to match the key's leading segment.
smoke_conventions_rune() {
  local body=${1:-"Throwaway conventions for an orcha smoke run."}
  sbdd rune set conventions/main --kind conventions \
    --title "Team conventions" --body "$body" --silent >/dev/null \
    || fail "rune set conventions/main failed"
}

# ---------------------------------------------------------------------------
# Configuration
# ---------------------------------------------------------------------------

# smoke_write_config [max-active] [extra-yaml] [poll-interval] — replace
# .orcha/config.yaml with a smoke-sized configuration.
#
# manage-server is forced off: a smoke run must never download a model or
# spawn llama-server. Tests that need the classifier point llm.base-url at an
# already-running server via LLAMA_URL. poll-interval overrides
# dispatch.poll-interval (default DefaultInterval, 15s) for tests that need to
# observe multiple reconciliation passes without an inflated timeout budget.
smoke_write_config() {
  local max_active=${1:-1} extra=${2:-} poll_interval=${3:-}
  cat >"$CONFIG_PATH" <<YAML
project:
  name: ${PROJECT_NAME}
dispatch:
  max-active: ${max_active}
YAML
  if [[ -n "$poll_interval" ]]; then
    printf '  poll-interval: %s\n' "$poll_interval" >>"$CONFIG_PATH"
  fi
  cat >>"$CONFIG_PATH" <<YAML
llm:
  base-url: ${LLAMA_URL:-http://127.0.0.1:8083}
  model: ${CLASSIFIER_MODEL:-gemma-4-e4b}
  manage-server: false
YAML
  if [[ -n "$extra" ]]; then
    printf '%s\n' "$extra" >>"$CONFIG_PATH"
  fi
}

# ---------------------------------------------------------------------------
# Daemon lifecycle
# ---------------------------------------------------------------------------

# smoke_start_daemon [extra orcha-daemon flags...] — start the daemon in a
# detached tmux driver session and wait for its web server.
#
# Sets WEB_ADDR / API_BASE from the daemon's own `web.started` log line, so the
# test never guesses a port.
smoke_start_daemon() {
  local extra_args=""
  (( $# > 0 )) && extra_args=" $*"
  smoke_start_tmux
  smoke_commit "smoke: pre-daemon state"
  tmux new-session -d -s "$DAEMON_SESSION" -n driver \
    "cd '$PROJECT_DIR' && '$ORCHA_BIN' daemon --web-addr 127.0.0.1:0${extra_args} >'$DAEMON_LOG' 2>&1"

  wait_for 45 500 "daemon to log web.started (see $DAEMON_LOG)" \
    bash -c "grep -q 'msg=web.started' '$DAEMON_LOG'"
  WEB_ADDR=$(grep 'msg=web.started' "$DAEMON_LOG" \
    | grep -oE 'addr=[^ ]+' | cut -d= -f2 | tail -1)
  [[ -n "$WEB_ADDR" ]] || fail "could not extract the web address from $DAEMON_LOG"
  API_BASE="http://${WEB_ADDR}"

  wait_for 15 500 "target tmux session $TARGET_SESSION to exist" \
    tmux has-session -t "$TARGET_SESSION"
  note "daemon up: web=$API_BASE tmux=$TARGET_SESSION log=$DAEMON_LOG"
}

# smoke_window_for <card-id> — echo the dispatch window name for a card.
#
# tmux window names follow '[<role>] <card-id> <short desc>'.
smoke_window_for() {
  tmux list-windows -t "$TARGET_SESSION" -F '#{window_name}' 2>/dev/null \
    | grep -E "(^|[[:space:]])$1([[:space:]]|\$)" | head -1 || true
}

# smoke_wait_window <card-id> [timeout-sec] — wait for a dispatch window.
smoke_wait_window() {
  local id=$1 timeout=${2:-45}
  wait_for "$timeout" 1000 "a dispatch window for $id in $TARGET_SESSION" \
    bash -c "tmux list-windows -t '$TARGET_SESSION' -F '#{window_name}' | grep -qE '(^|[[:space:]])${id}([[:space:]]|\$)'"
}

# smoke_assert_worker_cwd <card-id> <requested-directory> — verify the actual
# pane cwd before waiting for artifacts named or indexed by that directory.
smoke_assert_worker_cwd() {
  local id=$1 expected=$2 actual
  [[ -d "$expected" ]] || fail "requested worker cwd for $id does not exist: '$expected' (see $DAEMON_LOG)"
  actual=$(tmux list-windows -t "=$TARGET_SESSION" -F '#{window_name}	#{pane_current_path}' \
    | awk -F '\t' -v id="$id" '{ split($1, name, " "); if (name[2] == id) print $2 }') \
    || fail "could not inspect the worker cwd for $id in $TARGET_SESSION (socket directory $SMOKE_TMUX_DIR)"
  # Compare directory identity so /tmp and /private/tmp are equivalent on macOS.
  [[ "$actual" == /* && "$actual" -ef "$expected" ]] \
    || fail "worker cwd for $id in $TARGET_SESSION: expected '$expected', got '${actual:-<unavailable>}'. Rerun with KEEP=1 to inspect tmux (socket directory $SMOKE_TMUX_DIR) and $DAEMON_LOG."
}

# smoke_wait_no_window <window-name> [timeout-sec] — wait for a window to go.
smoke_wait_no_window() {
  local win=$1 timeout=${2:-45}
  wait_for "$timeout" 1000 "window '$win' to disappear from $TARGET_SESSION" \
    bash -c "! tmux list-windows -t '$TARGET_SESSION' -F '#{window_name}' 2>/dev/null | grep -qxF '$win'"
}

# smoke_wait_log <pattern> <what> [timeout-sec] — wait for a daemon log line.
smoke_wait_log() {
  local pattern=$1 what=$2 timeout=${3:-60}
  wait_for "$timeout" 1000 "$what" \
    bash -c "grep -Eq '$pattern' '$DAEMON_LOG'"
}

# smoke_count_log <pattern> — echo how many daemon log lines match pattern.
smoke_count_log() {
  grep -Ec "$1" "$DAEMON_LOG" 2>/dev/null || true
}

# ---------------------------------------------------------------------------
# Fake agent runtime
# ---------------------------------------------------------------------------

# smoke_write_fake_claude <dir> <mode> — write a fake `claude` binary plus the
# zsh startup files needed to keep it ahead of the real CLI on PATH.
#
# Modes:
#   ready   prints the Claude Code ready markers, echoes the kickoff prompt
#           into the pane, records a JSONL user turn so the daemon's verified
#           prompt delivery succeeds, then blocks. Used to exercise dispatch
#           and window lifecycle without running a real agent. When the spawned
#           window has ORCHA_SMOKE_MARKER set, an assistant turn carrying that
#           marker is appended to the transcript, which is how conversation
#           ingest can be asserted on (agent windows are captured from the
#           Claude JSONL transcript, not from pane output).
#   never   never prints a ready marker, so the daemon's bootstrap times out
#           (DefaultReadyTimeout) and the card is recovered by reconciliation.
#
# Shell startup isolation: zsh sources .zshenv for every instance and .zprofile
# for login shells (after /etc/zprofile's path_helper resets PATH on macOS), so
# both files re-assert the fake-first PATH. BASH_ENV=/dev/null covers bash.
smoke_write_fake_claude() {
  local dir=$1 mode=${2:-ready}
  mkdir -p "$dir"

  case "$mode" in
    ready)
      cat >"${dir}/claude" <<'FAKE_READY'
#!/usr/bin/env bash
# Fake claude (mode: ready) for orcha smoke tests.
# Orcha may register capture against the exact session ID passed to Claude.
session_id=''
while (( $# )); do
    if [[ "$1" == "--session-id" ]]; then
        session_id="$2"
        break
    fi
    shift
done
# Echo stays off: Claude draws its own input, and a frozen pane keeps the
# daemon's nudges from registering as activity.
stty -echo 2>/dev/null || true
printf 'Claude Code v0.0.0\n'
# Enable bracketed paste, as Claude does. Orcha refuses to paste without it.
printf '\033[?2004h'
# U+276F HEAVY RIGHT-POINTING ANGLE QUOTATION MARK — matches claudeInputMarker.
printf '\xe2\x9d\xaf '

# Read the kickoff: one bracketed paste followed by Enter. Until Enter, show the
# placeholder that Claude folds a long paste into. Orcha waits for it, and the
# text itself could wrap at any column, where orcha would not recognize it.
paste_start=$'\033[200~'
paste_end=$'\033[201~'
full_kickoff=''
pasted=0
while IFS= read -r line; do
    if [[ "$line" == "$paste_start"* ]]; then
        pasted=1
        line=${line#"$paste_start"}
        printf '[Pasted text #1]'
    fi
    full_kickoff="${full_kickoff}${line%"$paste_end"}
"
    if (( ! pasted )) || [[ "$line" == *"$paste_end" ]]; then break; fi
done
# Submitted: the text moves to the transcript above an empty input line.
printf '\r\033[K%s\n\xe2\x9d\xaf ' "$full_kickoff"

# Record a JSONL user turn so conversation.WaitForUserTurn (used by the
# daemon's verified prompt delivery) observes the paste. The directory slug
# must match conversation.ClaudeProjectDir exactly: symlink-resolved cwd with
# every non-alphanumeric character replaced by '-'.
sanitized=$(cd "$PWD" && pwd -P | sed 's/[^A-Za-z0-9]/-/g')
jsonl_dir="$HOME/.claude/projects/$sanitized"
mkdir -p "$jsonl_dir"
# Archive the kickoff verbatim. tmux pane capture wraps and truncates long
# lines, so assertions about prompt content read this file instead.
if [[ -n "${ORCHA_SMOKE_KICKOFF_DIR:-}" ]]; then
    mkdir -p "$ORCHA_SMOKE_KICKOFF_DIR"
    printf '%s' "$full_kickoff" >"${ORCHA_SMOKE_KICKOFF_DIR}/$(basename "$PWD").txt"
    # Archive BDD_WORKSPACE unconditionally, even when unset, so an empty file
    # is a distinguishable "orcha did not set it" signal rather than looking
    # like the fake runtime never ran at all.
    printf '%s' "${BDD_WORKSPACE:-}" >"${ORCHA_SMOKE_KICKOFF_DIR}/$(basename "$PWD").workspace.txt"
fi

tmpfile=$(mktemp)
printf '%s' "$full_kickoff" >"$tmpfile"
python3 - "$jsonl_dir" "$tmpfile" "${ORCHA_SMOKE_MARKER:-}" "$(cd "$PWD" && pwd -P)" "$session_id" <<'PYEOF'
import json, os, sys, time, uuid
outdir, content_file, marker, cwd, session_id = sys.argv[1:]
with open(content_file) as f:
    content = f.read()
os.remove(content_file)
# Include cwd and timestamp for sessions that use transcript discovery.
now = time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime())
events = [{
    'type': 'user',
    'cwd': cwd,
    'timestamp': now,
    'message': {'role': 'user', 'content': [{'type': 'text', 'text': content}]},
}]
if marker:
    events.append({
        'type': 'assistant',
        'cwd': cwd,
        'timestamp': now,
        'message': {'role': 'assistant', 'content': [{'type': 'text', 'text': marker}]},
    })
with open(os.path.join(outdir, (session_id or str(uuid.uuid4())) + '.jsonl'), 'w') as f:
    for event in events:
        f.write(json.dumps(event) + '\n')
PYEOF

# tail -f is portable; `sleep infinity` is not.
exec tail -f /dev/null
FAKE_READY
      ;;
    never)
      cat >"${dir}/claude" <<'FAKE_NEVER'
#!/usr/bin/env bash
# Fake claude (mode: never-ready) for orcha smoke tests: prints no interactive
# prompt marker, so the daemon's bootstrap readiness wait times out.
exec tail -f /dev/null
FAKE_NEVER
      ;;
    *)
      fail "smoke_write_fake_claude: unknown mode '$mode'"
      ;;
  esac
  chmod +x "${dir}/claude"

  KICKOFF_DIR="${dir}/kickoffs"
  mkdir -p "$KICKOFF_DIR"
  FAKE_AGENT_PATH="${dir}:${PATH}"
  mkdir -p "${dir}/zdotdir"
  printf 'export PATH="%s"\n' "$FAKE_AGENT_PATH" >"${dir}/zdotdir/.zshenv"
  printf 'export PATH="%s"\n' "$FAKE_AGENT_PATH" >"${dir}/zdotdir/.zprofile"
  note "fake claude (mode: $mode) written to ${dir}/claude"
}

# smoke_fake_agent_yaml <dir> — the `agents:` block that puts the fake claude
# ahead of the real one for every window the daemon spawns.
smoke_fake_agent_yaml() {
  local dir=$1
  cat <<YAML
agents:
  - name: claude
    envs:
      PATH: ${dir}:${PATH}
      ZDOTDIR: ${dir}/zdotdir
      BASH_ENV: /dev/null
      ORCHA_SMOKE_KICKOFF_DIR: ${dir}/kickoffs
YAML
}

# smoke_kickoff_file <worktree-path> — echo the archived kickoff prompt path.
#
# The fake claude (mode: ready) writes the verbatim prompt it received to
# <fake-dir>/kickoffs/<basename of its cwd>.txt.
smoke_kickoff_file() {
  printf '%s/%s.txt\n' "$KICKOFF_DIR" "$(basename "$1")"
}

# smoke_workspace_file <worktree-path> — echo the archived BDD_WORKSPACE path.
#
# The fake claude (mode: ready) writes its own BDD_WORKSPACE (or an empty
# string if unset) to <fake-dir>/kickoffs/<basename of its cwd>.workspace.txt,
# the sibling of the file smoke_kickoff_file locates.
smoke_workspace_file() {
  printf '%s/%s.workspace.txt\n' "$KICKOFF_DIR" "$(basename "$1")"
}

# ---------------------------------------------------------------------------
# Fake opencode runtime
# ---------------------------------------------------------------------------

# smoke_write_fake_opencode <dir> — build the fake opencode CLI into dir and
# set the globals its agent configuration needs.
#
# Sets: FAKE_OPENCODE_DIR, FAKE_OPENCODE_XDG, FAKE_OPENCODE_DB,
#       FAKE_OPENCODE_STATE_DIR.
#
# Unlike smoke_write_fake_claude, this fake is a compiled binary rather than a
# shell script: it stands in for both OpenCode's HTTP server and its TUI, and
# writes its SQLite database. See tests/fakeopencode.
#
# The agents get XDG directories inside the throwaway instance, so the real
# OpenCode database, config and service state are out of reach even if a real
# opencode were started by mistake. Orcha finds the database there by itself,
# through `opencode debug paths db`.
smoke_write_fake_opencode() {
  local dir=$1
  [[ -n "${REPO_ROOT:-}" ]] || fail "smoke_write_fake_opencode: REPO_ROOT is not set"
  mkdir -p "$dir"

  (cd "$REPO_ROOT" && go build -o "${dir}/opencode" ./tests/fakeopencode) \
    || fail "go build ./tests/fakeopencode failed"

  FAKE_OPENCODE_DIR="$dir"
  FAKE_OPENCODE_XDG="${dir}/xdg"
  FAKE_OPENCODE_DB="${FAKE_OPENCODE_XDG}/data/opencode/opencode.db"
  FAKE_OPENCODE_STATE_DIR="${dir}/state"
  # Inherited by the daemon, these would override the XDG location.
  unset ORCHA_OPENCODE_DB_PATH OPENCODE_DB
  mkdir -p "$FAKE_OPENCODE_STATE_DIR"

  # Same shell-startup isolation as the claude fake: zsh sources .zshenv for
  # every instance and .zprofile for login shells, and either could re-order a
  # real opencode ahead of this one on PATH.
  mkdir -p "${dir}/zdotdir"
  printf 'export PATH="%s"\n' "${dir}:${PATH}" >"${dir}/zdotdir/.zshenv"
  printf 'export PATH="%s"\n' "${dir}:${PATH}" >"${dir}/zdotdir/.zprofile"
  note "fake opencode built at ${dir}/opencode (db: $FAKE_OPENCODE_DB)"
}

# smoke_fake_opencode_agent_yaml <agent-name> <mode> [marker] — emit one entry
# for the config's `agents:` sequence, wired to the fake built by
# smoke_write_fake_opencode.
#
# mode is the fake's ORCHA_FAKE_OPENCODE_MODE (ready, permission, pane-only,
# premature-stop).
# The caller emits the `agents:` key itself, so several agents can share one
# block.
smoke_fake_opencode_agent_yaml() {
  local name=$1 mode=$2 marker=${3:-}
  [[ -n "${FAKE_OPENCODE_DIR:-}" ]] \
    || fail "smoke_fake_opencode_agent_yaml: call smoke_write_fake_opencode first"
  # agentcfg requires every opencode-family agent to name both a model and a
  # reviewer. The reviewer is inert in a self-test smoke (those cards finalize
  # without a review round), but it must resolve to a configured agent.
  cat <<YAML
  - name: ${name}
    model: openrouter/z-ai/glm-5.3-flash
    effort: high
    reviewer: claude
    envs:
      PATH: ${FAKE_OPENCODE_DIR}:${PATH}
      ZDOTDIR: ${FAKE_OPENCODE_DIR}/zdotdir
      BASH_ENV: /dev/null
      XDG_DATA_HOME: ${FAKE_OPENCODE_XDG}/data
      XDG_CONFIG_HOME: ${FAKE_OPENCODE_XDG}/config
      XDG_STATE_HOME: ${FAKE_OPENCODE_XDG}/state
      XDG_CACHE_HOME: ${FAKE_OPENCODE_XDG}/cache
      ORCHA_FAKE_OPENCODE_MODE: ${mode}
      ORCHA_FAKE_OPENCODE_STATE_DIR: ${FAKE_OPENCODE_STATE_DIR}
      ORCHA_FAKE_OPENCODE_MARKER: ${marker}
YAML
}

# smoke_opencode_state_file <worktree-path> <suffix> — echo the path the fake
# opencode records per launch directory (invocations.jsonl, probes.jsonl,
# sessions.jsonl, models.jsonl, prompts.jsonl, answers.jsonl, rejected.jsonl).
smoke_opencode_state_file() {
  printf '%s/%s.%s\n' "$FAKE_OPENCODE_STATE_DIR" "$(basename "$1")" "$2"
}

# smoke_assert_opencode_contract — fail if the fake opencode refused any
# command line or request during the run. Orcha can hide a refusal by retrying.
smoke_assert_opencode_contract() {
  local rejected
  rejected=$(find "$FAKE_OPENCODE_STATE_DIR" -name '*.rejected.jsonl' -exec cat {} +)
  [[ -z "$rejected" ]] || fail "the fake opencode refused what orcha sent: $rejected"
}
