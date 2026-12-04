# shellcheck shell=bash
#
# Shared helpers for the Director plan-approval e2e scenarios
# (tests/director_plan_approval_dashboard_e2e.sh and
# tests/director_plan_approval_tui_e2e.sh).
#
# Both scripts source tests/lib/orcha_smoke.sh first, then this file. The load
# order matters: this file calls smoke_* helpers (step/note/fail/wait_for/...)
# defined there.
#
# What these helpers encode, once, for both scenarios:
#   - Extracting the exact Director post-approval reminder needle from
#     internal/directorsess/runtime.go (the same substring
#     conversation.WaitForUserTurn is asked to find in production), so the
#     assertion never drifts from what the runtime actually verifies.
#   - Driving a real director session through the webapi into plan mode with
#     a prompt that is unambiguous enough to clear the Director's two
#     confidence bars without an AskUserQuestion round-trip.
#   - Scanning the *real* Claude JSONL transcript (never pane text) for that
#     reminder as a new user turn after a baseline timestamp — the load
#     bearing assertion this whole card exists to add.
#   - Diffing bdd card ids in the isolated workspace before/after approval,
#     for the AC4 behavioural assertion.
#   - Extracting unsubmitted composer text and counting duplicate copies of
#     the reminder needle in a captured pane (pa_composer_text,
#     pa_needle_count), for the dashboard scenario's post-approval composer
#     assertion (bdd orcha-rivffh).
#   - Honest-failure diagnostics: pane capture + JSONL excerpt, whether the
#     504 + retry-post-approval fallback was used, and a classification of
#     which of the three failure modes in the bug report occurred (approval
#     never registered / reminder never typed / reminder typed but never
#     submitted).

# pa_extract_needle — sets NEEDLE to the same substring
# conversation.PasteNeedle(directorPostApproveReminder) computes in
# production (last 80 bytes of the reminder's single line), parsed live from
# internal/directorsess/runtime.go rather than hardcoded, so the harness
# tracks the production string instead of silently drifting from it.
pa_extract_needle() {
  [[ -n "${REPO_ROOT:-}" ]] || fail "pa_extract_needle: REPO_ROOT is not set"
  local src="${REPO_ROOT}/internal/directorsess/runtime.go"
  [[ -f "$src" ]] || fail "pa_extract_needle: $src not found"
  NEEDLE=$(python3 - "$src" <<'PYEOF'
import re, sys
path = sys.argv[1]
line = None
for l in open(path, encoding="utf-8"):
    if "directorPostApproveReminder = " in l:
        line = l
        break
if line is None:
    sys.exit("directorPostApproveReminder const not found in " + path)
rhs = line.split("directorPostApproveReminder = ", 1)[1].strip()

# Parse Go string-literal tokens directly rather than splitting on " + ",
# since the reminder's own text contains the substring " + " (e.g. "card ids
# + one-line purpose each"), which would otherwise be mistaken for a token
# separator.
out = []
i, n = 0, len(rhs)
quote_chars = chr(96) + '"'  # backtick, double-quote — spelled via chr() to
                              # keep a literal backtick out of this heredoc,
                              # which otherwise confuses bash's $(...) lexer
while i < n:
    c = rhs[i]
    if c in quote_chars:
        j = rhs.index(c, i + 1)
        out.append(rhs[i + 1:j])
        i = j + 1
    elif c in " +":
        i += 1
    else:
        sys.exit("unrecognized Go source at byte %d: %r" % (i, rhs[i:i + 20]))
full = "".join(out)
needle = full.encode("utf-8")[-80:].decode("utf-8", errors="ignore")
print(needle)
PYEOF
) || fail "pa_extract_needle: failed to parse directorPostApproveReminder"
  [[ -n "$NEEDLE" ]] || fail "pa_extract_needle: extracted needle is empty"
  note "reminder needle (last 80 bytes of directorPostApproveReminder): $NEEDLE"
}

# pa_codex_plan_mode_fragment — echo codexPlanModeFragment
# (internal/directorsess/runtime.go), the substring present in both codex's
# idle ("Plan mode (shift+tab to cycle)") and working ("Plan mode") footer,
# parsed live from source rather than hardcoded so the denial/re-plan
# scenario's "still in plan mode" pane assertion tracks the production
# constant instead of silently drifting from it.
pa_codex_plan_mode_fragment() {
  [[ -n "${REPO_ROOT:-}" ]] || fail "pa_codex_plan_mode_fragment: REPO_ROOT is not set"
  local src="${REPO_ROOT}/internal/directorsess/runtime.go"
  [[ -f "$src" ]] || fail "pa_codex_plan_mode_fragment: $src not found"
  local frag
  frag=$(python3 - "$src" <<'PYEOF'
import re, sys
path = sys.argv[1]
for line in open(path, encoding="utf-8"):
    if "codexPlanModeFragment = " in line:
        m = re.search(r'codexPlanModeFragment = "([^"]*)"', line)
        if m:
            print(m.group(1))
            sys.exit(0)
sys.exit("codexPlanModeFragment const not found in " + path)
PYEOF
) || fail "pa_codex_plan_mode_fragment: failed to parse codexPlanModeFragment"
  [[ -n "$frag" ]] || fail "pa_codex_plan_mode_fragment: extracted fragment is empty"
  printf '%s' "$frag"
}

# pa_now_epoch — echo the current wall-clock time as a sub-second-precision
# Unix epoch (e.g. "1755100367.482913").
#
# Deliberately not `date +%s`: that truncates to whole seconds, which the
# orcha-wyjuu7 review flagged as a false-pass hazard — an assistant/user
# event emitted by the pre-approval plan turn earlier in the same wall-clock
# second as the approval action can satisfy a whole-second baseline
# immediately, even though it predates the approval. And not `date +%s.%N`
# either: BSD date (macOS) doesn't support %N and would silently emit the
# literal string "N". python3's time.time() gives microsecond resolution
# portably on both.
pa_now_epoch() {
  python3 -c 'import time; print(f"{time.time():.6f}")'
}

# pa_free_port — echo a currently-unused TCP port on 127.0.0.1.
#
# Deliberately not `--web-addr 127.0.0.1:0` (what tests/lib/orcha_smoke.sh's
# smoke_start_daemon uses by default): main.go plumbs the literal --web-addr
# flag value into directorsess.NewRuntime as the Director's ORCHA_WEB_ADDR,
# not the address actually bound after an OS-assigned port resolves. A
# Director spawned with ORCHA_WEB_ADDR=127.0.0.1:0 has its
# `orcha hook pretooluse` calls dial port 0 literally and fail
# ("can't assign requested address"), silently disabling the PreToolUse hook
# that's supposed to synthesize the ExitPlanMode/AskUserQuestion conversation
# row immediately (internal/webapi/director.go:1577) — which is exactly the
# mechanism this harness needs working to ever observe windowStatus=attention
# before a plan is answered. Picking a concrete port up front and passing it
# explicitly keeps ORCHA_WEB_ADDR accurate.
pa_free_port() {
  python3 -c '
import socket
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
s.bind(("127.0.0.1", 0))
print(s.getsockname()[1])
s.close()
'
}

# pa_write_config [runtime] — a claude-director or codex-director agent block.
#
# runtime "claude" (default): permission-mode: auto, which makes Spawn pass
# --permission-mode plan directly to the claude binary for a plan-mode session
# (internal/directorsess/runtime.go Spawn), rather than relying on a BTab-loop
# verification of the TUI footer. Deterministic entry into plan mode is worth
# preferring over exercising the BTab path here: this card verifies transcript
# delivery after approval, not plan-mode entry.
#
# runtime "codex": no permission-mode override. Unlike Claude, spawnCodex has
# no deterministic plan-mode launch flag (bdd orcha-cqdjrj finding F2) — every
# codex plan-mode session enters plan mode via the same BTab-verification loop
# regardless of permission mode, so overriding it here buys no determinism.
# The built-in codex-director default (Yolo:
# --dangerously-bypass-approvals-and-sandbox) is kept so the Director can run
# `bdd create` after approval without hitting the sandboxed --full-auto mode.
#
# runtime "claude-yolo": claude-director with no permission-mode override, so
# it keeps the built-in default (agentruntime.ClaudePermissionYolo,
# --dangerously-skip-permissions). Unlike "claude" above, this is the
# permission mode the BTab-driven plan-mode toggle (SetPlanMode,
# internal/directorsess/runtime.go) actually exercises: ClaudePermissionAuto
# agents skip BTab entirely and their footer never shows "bypass permissions
# on" (see SetPlanMode's doc comment), which would make the toggle scenario's
# pane assertions vacuous. Use this runtime for any scenario whose point is to
# observe the BTab loop itself, not just the store's plan_mode value.
pa_write_config() {
  local runtime=${1:-claude}
  case "$runtime" in
    claude)
      smoke_write_config 0 "$(cat <<'YAML'
agents:
  - name: claude-director
    permission-mode: auto
YAML
)"
      ;;
    claude-yolo)
      smoke_write_config 0 "$(cat <<'YAML'
agents:
  - name: claude-director
YAML
)"
      ;;
    codex)
      smoke_write_config 0 "$(cat <<'YAML'
agents:
  - name: codex-director
YAML
)"
      ;;
    *)
      fail "pa_write_config: unknown runtime '$runtime'"
      ;;
  esac
}

# pa_codex_home — echo the codex config home (CODEX_HOME override or
# ~/.codex), matching internal/webapi/codex_usage.go's credPath resolution.
pa_codex_home() {
  printf '%s\n' "${CODEX_HOME:-$HOME/.codex}"
}

# pa_codex_authenticated — exit 0 when a codex auth.json is present. This is a
# presence check only (same signal internal/webapi/codex_usage.go reads for
# usage stats), not a live login probe — good enough to decide whether to skip
# the codex e2e scenarios cleanly rather than let them time out against an
# unauthenticated CLI.
pa_codex_authenticated() {
  [[ -f "$(pa_codex_home)/auth.json" ]]
}

# pa_codex_trust_dir <dir> — pre-accept codex's "Do you trust the contents of
# this directory?" prompt for dir (symlink-resolved cwd, e.g. via
# `pa_resolved_dir`) by adding a [projects."<dir>"] trust_level = "trusted"
# block to the real codex config (pa_codex_home()/config.toml — CODEX_HOME
# cannot be overridden per-instance for this harness: internal/conversation/
# codex_jsonl.go's codexSessionsRoot() always reads $HOME/.codex/sessions,
# ignoring CODEX_HOME, so orcha's own rollout ingest — and this harness's
# rollout scanning — would silently stop finding the transcript if codex
# wrote sessions somewhere else).
#
# Without this, every codex-director session in a fresh /tmp project
# directory hangs: internal/agentruntime/runtime.go's Codex IsReady only
# checks the foreground process name, not pane content, so
# waitForReadyRuntime reports ready while the pane still shows the trust
# dialog, and the BTab plan-mode loop that follows immediately exhausts its
# budget against a dialog BTab does nothing to. Verified live against
# codex-cli 0.147.0 while building this harness (bdd orcha-2pe76s); filed as
# a product gap for the programmer role rather than patched here.
#
# A no-op (leaving PA_CODEX_TRUST_ADDED at its previous value) if dir is
# already trusted, so pa_codex_untrust_dir never removes a human's
# pre-existing trust entry — TOML also disallows duplicate [projects."dir"]
# tables, so appending a second one would corrupt the file. Sets
# PA_CODEX_TRUST_ADDED=1 when it adds one, for pa_codex_untrust_dir to
# consume.
PA_CODEX_TRUST_ADDED=0
pa_codex_trust_dir() {
  local dir=$1
  local cfg
  cfg="$(pa_codex_home)/config.toml"
  mkdir -p "$(dirname "$cfg")"
  touch "$cfg"
  if grep -qF "[projects.\"${dir}\"]" "$cfg" 2>/dev/null; then
    note "codex: $dir already trusted in $cfg — leaving as-is"
    return
  fi
  {
    printf '\n# orcha-e2e-trust:%s — added by tests/lib/director_plan_approval.sh; safe to remove\n' "$dir"
    printf '[projects."%s"]\n' "$dir"
    printf 'trust_level = "trusted"\n'
  } >>"$cfg"
  PA_CODEX_TRUST_ADDED=1
  note "codex: added a throwaway trust entry for $dir to $cfg"
}

# pa_codex_untrust_dir <dir> — remove the trust entry pa_codex_trust_dir added
# (identified by its orcha-e2e-trust:<dir> marker comment), if any. No-op if
# pa_codex_trust_dir found dir already trusted (PA_CODEX_TRUST_ADDED=0).
# Intended for smoke_cleanup_extra so a run never leaves throwaway /tmp
# directories permanently trusted in the developer's real codex config.
pa_codex_untrust_dir() {
  local dir=$1
  [[ "$PA_CODEX_TRUST_ADDED" == "1" ]] || return 0
  local cfg
  cfg="$(pa_codex_home)/config.toml"
  [[ -f "$cfg" ]] || return 0
  python3 - "$cfg" "$dir" <<'PYEOF' || true
import sys
path, dir_ = sys.argv[1], sys.argv[2]
marker = "# orcha-e2e-trust:%s — added by tests/lib/director_plan_approval.sh; safe to remove" % dir_
with open(path, encoding="utf-8") as f:
    lines = f.readlines()
out = []
i = 0
while i < len(lines):
    if lines[i].rstrip("\n") == marker:
        i += 1
        while i < len(lines) and lines[i].strip() != "" and not lines[i].startswith("#"):
            i += 1
        continue
    out.append(lines[i])
    i += 1
with open(path, "w", encoding="utf-8") as f:
    f.writelines(out)
PYEOF
  note "codex: removed the throwaway trust entry for $dir from $cfg"
}

# pa_claude_trust_dir <dir> — pre-accept claude's "Is this a project you
# created or one you trust?" workspace-trust dialog for dir by setting
# hasTrustDialogAccepted=true on dir's entry in the real
# ~/.claude.json (the projects map --dangerously-skip-permissions does NOT
# bypass; verified live against claude-cli 2.1.247 while building the
# plan-mode-toggle e2e harness, bdd orcha-ijd4qs). ~/.claude.json cannot be
# relocated per-instance (no CLAUDE_HOME-style override, unlike codex's
# CODEX_HOME), so this mutates the developer's real file directly, mirroring
# pa_codex_trust_dir's approach for codex's config.toml.
#
# Without this, every claude-director session spawned into a fresh /tmp
# project directory hangs: Spawn's waitForReadyRuntime only recognizes the
# claude TUI's normal banner, not the trust dialog, so it exhausts
# directorReadyTimeout (10s, internal/directorsess/runtime.go:27) while the
# pane still shows "Yes, I trust this folder" / "No, exit", and Spawn returns
# a 500 before ever reaching the BTab plan-mode loop this harness exists to
# exercise. Filed as a product gap for the programmer role rather than
# patched here (see pa_codex_trust_dir's identical rationale for codex).
#
# Handles two cases so pa_claude_untrust_dir can cleanly revert either one:
#   - dir has no entry yet (the common case for a throwaway /tmp project):
#     records mode "new" so cleanup deletes the whole entry.
#   - dir already has an entry with hasTrustDialogAccepted=false: records
#     mode "existing" so cleanup resets it to false rather than deleting a
#     real project's settings.
# A no-op (PA_CLAUDE_TRUST_ADDED left at its previous value) if dir is already
# trusted.
PA_CLAUDE_TRUST_ADDED=0
PA_CLAUDE_TRUST_MODE=""
pa_claude_trust_dir() {
  local dir=$1
  local cfg="${HOME}/.claude.json"
  [[ -f "$cfg" ]] || fail "pa_claude_trust_dir: $cfg not found"
  local result
  result=$(python3 - "$cfg" "$dir" <<'PYEOF'
import json, sys
path, dir_ = sys.argv[1], sys.argv[2]
with open(path, encoding="utf-8") as f:
    data = json.load(f)
projects = data.setdefault("projects", {})
entry = projects.get(dir_)
if entry is not None and entry.get("hasTrustDialogAccepted"):
    print("noop")
    sys.exit(0)
mode = "existing" if entry is not None else "new"
if entry is None:
    entry = {}
    projects[dir_] = entry
entry["hasTrustDialogAccepted"] = True
with open(path, "w", encoding="utf-8") as f:
    json.dump(data, f)
print(mode)
PYEOF
) || fail "pa_claude_trust_dir: failed to update $cfg for $dir"
  if [[ "$result" == "noop" ]]; then
    note "claude: $dir already trust-accepted in $cfg — leaving as-is"
    return
  fi
  PA_CLAUDE_TRUST_ADDED=1
  PA_CLAUDE_TRUST_MODE="$result"
  note "claude: marked $dir trust-accepted in $cfg (mode=$result)"
}

# pa_claude_untrust_dir <dir> — revert what pa_claude_trust_dir did for dir,
# if anything (PA_CLAUDE_TRUST_ADDED=0 is a no-op). mode "new" deletes the
# whole projects[dir] entry; mode "existing" resets hasTrustDialogAccepted to
# false rather than deleting settings that predate this harness.
pa_claude_untrust_dir() {
  local dir=$1
  [[ "$PA_CLAUDE_TRUST_ADDED" == "1" ]] || return 0
  local cfg="${HOME}/.claude.json"
  [[ -f "$cfg" ]] || return 0
  python3 - "$cfg" "$dir" "$PA_CLAUDE_TRUST_MODE" <<'PYEOF' || true
import json, sys
path, dir_, mode = sys.argv[1], sys.argv[2], sys.argv[3]
with open(path, encoding="utf-8") as f:
    data = json.load(f)
projects = data.get("projects", {})
if dir_ not in projects:
    sys.exit(0)
if mode == "new":
    del projects[dir_]
else:
    projects[dir_]["hasTrustDialogAccepted"] = False
with open(path, "w", encoding="utf-8") as f:
    json.dump(data, f)
PYEOF
  note "claude: reverted the throwaway trust entry for $dir in $cfg (mode=$PA_CLAUDE_TRUST_MODE)"
}

# pa_claude_accept_trust_dialog <dir> — trust the throwaway fixture dir by
# answering Claude's own workspace-trust dialog in a separate pane, before the
# daemon starts. Claude records the trust itself, so the harness never rewrites
# the live, shared ~/.claude.json. The flip side: Claude's entry for the fixture
# path stays there after teardown.
pa_claude_trust_pane() { tmux capture-pane -p -t "=$1:" 2>/dev/null; }
pa_claude_trust_pane_has() { pa_claude_trust_pane "$1" | grep -Eq "$2"; }
pa_claude_trust_pane_lacks() { ! pa_claude_trust_pane_has "$1" "$2"; }

pa_claude_accept_trust_dialog() {
  local dir=$1 session="${DAEMON_SESSION}-trust"
  local yes='Yes, I trust this folder'
  local selected="❯.*${yes}"
  smoke_start_tmux
  tmux new-session -d -s "$session" -x 120 -y 40 -c "$dir" claude \
    || fail "pa_claude_accept_trust_dialog: could not start claude in $dir"
  pa_poll 30 1 pa_claude_trust_pane_has "$session" "$yes" || {
    pa_claude_trust_pane "$session" >&2
    fail "claude never showed its workspace-trust dialog for $dir"
  }
  # The dialog can ignore input while it is still rendering, and its default is
  # "No, exit": move until Yes is visibly selected, and only then confirm.
  local attempt
  for attempt in 1 2 3 4 5; do
    sleep 1
    pa_claude_trust_pane_has "$session" "$selected" && break
    tmux send-keys -t "=${session}:" Down
  done
  pa_claude_trust_pane_has "$session" "$selected" || {
    pa_claude_trust_pane "$session" >&2
    fail "could not select '$yes' for $dir"
  }
  tmux send-keys -t "=${session}:" Enter
  pa_poll 30 1 pa_claude_trust_pane_lacks "$session" "$yes" \
    || fail "claude's workspace-trust dialog for $dir did not close"
  # A claude that exited instead of continuing takes its session with it.
  sleep 2
  tmux has-session -t "=$session" 2>/dev/null \
    || fail "claude exited after the workspace-trust dialog for $dir"
  tmux kill-session -t "=$session"
  note "claude: accepted the workspace-trust dialog for $dir"
}

# pa_resolved_dir <dir> — echo the symlink-resolved absolute path for dir,
# the form codex itself uses to key trust entries and orcha uses to key the
# rollout session_meta.cwd match (mirrors pa_claude_project_dir's cwd
# resolution).
pa_resolved_dir() {
  ( cd "$1" && pwd -P )
}

# pa_create_plan_session <label> <prompt> [agent-name] — POST a plan-mode
# director session, echo its id. agent-name defaults to claude-director.
pa_create_plan_session() {
  local label=$1 prompt=$2 agent_name=${3:-claude-director}
  local resp_file status body
  resp_file=$(mktemp)
  status=$(curl -sS -m 15 \
    -X POST \
    -H "Content-Type: application/json" \
    -d "{\"agent_name\":$(python3 -c 'import json,sys; print(json.dumps(sys.argv[1]))' "$agent_name"),\"plan_mode\":true,\"label\":$(python3 -c 'import json,sys; print(json.dumps(sys.argv[1]))' "$label"),\"prompt\":$(python3 -c 'import json,sys; print(json.dumps(sys.argv[1]))' "$prompt")}" \
    -o "$resp_file" \
    -w '%{http_code}' \
    "${API_BASE}/api/director/sessions") || { rm -f "$resp_file"; fail "curl POST /api/director/sessions failed"; }
  body=$(cat "$resp_file"); rm -f "$resp_file"
  [[ "$status" == "201" ]] || { printf 'HTTP %s: %s\n' "$status" "$body" >&2; fail "POST /api/director/sessions returned HTTP $status, want 201"; }
  python3 -c 'import json,sys; print(json.loads(sys.stdin.read())["id"])' <<<"$body" \
    || fail "could not parse session id from response: $body"
}

# pa_send_followup_prompt <session-id> <text> <plan-mode true|false> — POST a
# follow-up prompt via the same route the dashboard composer uses. Used by the
# denial/re-plan scenario to trigger a second plan while still in plan mode.
pa_send_followup_prompt() {
  local id=$1 text=$2 plan_mode=$3
  local resp_file status body
  resp_file=$(mktemp)
  status=$(curl -sS -m 30 \
    -X POST \
    -H "Content-Type: application/json" \
    -d "{\"text\":$(python3 -c 'import json,sys; print(json.dumps(sys.argv[1]))' "$text"),\"plan_mode\":${plan_mode}}" \
    -o "$resp_file" \
    -w '%{http_code}' \
    "${API_BASE}/api/director/sessions/${id}/messages") || { rm -f "$resp_file"; fail "curl POST /api/director/sessions/${id}/messages failed"; }
  body=$(cat "$resp_file"); rm -f "$resp_file"
  [[ "$status" == "204" ]] || { printf 'HTTP %s: %s\n' "$status" "$body" >&2; fail "POST /api/director/sessions/${id}/messages returned HTTP $status, want 204"; }
}

# pa_has_plan_approval_message <session-id> — exit 0 if any plan_approval
# audit row exists in the session's message timeline (GET
# /api/director/sessions/{id}/messages). Used by the denial/re-plan scenario
# to assert no approval was ever recorded between the refusal and the second
# proposed plan.
pa_has_plan_approval_message() {
  local id=$1
  curl -fsS -m 5 "${API_BASE}/api/director/sessions/${id}/messages" 2>/dev/null \
    | python3 -c 'import json,sys
data = json.loads(sys.stdin.read())
sys.exit(0 if any(m.get("type") == "plan_approval" for m in data.get("messages", [])) else 1)' 2>/dev/null
}

# pa_session_field <id> <field> — echo one top-level field of the session JSON
# (camelCase fields: windowStatus, tmuxWindow, planMode, ...).
pa_session_field() {
  local id=$1 field=$2
  curl -fsS -m 5 "${API_BASE}/api/director/sessions/${id}" 2>/dev/null \
    | python3 -c 'import json,sys; print(json.loads(sys.stdin.read()).get(sys.argv[1], ""))' "$field" 2>/dev/null \
    || echo ""
}

# pa_poll <timeout-sec> <poll-sec> <cmd...> — poll cmd until it exits 0,
# returning 1 (never exiting the script) on timeout.
#
# Deliberately not tests/lib/orcha_smoke.sh's wait_for: wait_for calls fail()
# internally on timeout, which exits the process immediately and skips any
# diagnostic the caller wanted to print first (pa_diagnose_reminder_failure,
# pane captures, JSONL excerpts). Every plan-approval-specific wait that has
# an AC5 diagnostic attached to its failure path must use pa_poll so the
# caller's `if ! pa_wait_...; then <diagnose>; fail ...; fi` shape actually
# runs the diagnosis before exiting.
pa_poll() {
  local timeout=$1 poll_s=$2; shift 2
  local deadline=$(( $(date +%s) + timeout ))
  while (( $(date +%s) < deadline )); do
    "$@" && return 0
    sleep "$poll_s"
  done
  return 1
}

# pa_window_status_is <id> <status> — exit 0 when windowStatus matches.
pa_window_status_is() { [[ "$(pa_session_field "$1" windowStatus)" == "$2" ]]; }

# pa_plan_mode_is <id> <true|false> — exit 0 when the session's planMode field
# (JSON boolean, echoed by pa_session_field as Python's str(bool) —
# "True"/"False") matches the wanted true/false string.
pa_plan_mode_is() {
  local id=$1 want=$2 got
  got=$(pa_session_field "$id" planMode)
  case "$want" in
    true) [[ "$got" == "True" || "$got" == "true" ]] ;;
    false) [[ "$got" == "False" || "$got" == "false" ]] ;;
    *) fail "pa_plan_mode_is: want must be true or false, got '$want'" ;;
  esac
}

# pa_set_plan_mode <id> <true|false> — POST /api/director/sessions/{id}/plan-mode
# with {"enabled": <bool>}, echo the HTTP status code. Never fails on a
# non-204 response — callers assert the status themselves so they can print
# the response body and a pane/diagnostic capture first.
pa_set_plan_mode() {
  local id=$1 enabled=$2
  local resp_file status
  resp_file=$(mktemp)
  status=$(curl -sS -m 15 \
    -X POST \
    -H "Content-Type: application/json" \
    -d "{\"enabled\":${enabled}}" \
    -o "$resp_file" \
    -w '%{http_code}' \
    "${API_BASE}/api/director/sessions/${id}/plan-mode") || { rm -f "$resp_file"; fail "curl POST /api/director/sessions/${id}/plan-mode failed"; }
  cat "$resp_file" >&2
  rm -f "$resp_file"
  printf '%s' "$status"
}

# pa_has_pane_fragment <id> <fragment> — exit 0 once the session's tmux pane
# contains fragment as a literal substring.
pa_has_pane_fragment() {
  local id=$1 fragment=$2
  pa_capture_pane "$id" | grep -qF "$fragment"
}

# pa_wait_pane_fragment <id> <fragment> [timeout-sec] [poll-sec] — wait for
# fragment to appear in the session's tmux pane. Returns 1 on timeout instead
# of exiting (see pa_poll). Default timeout/poll mirror the runtime's own
# BTab-verification budget (planModeVerifyMaxAttempts x 100ms within a 3s
# wall-clock cap, internal/directorsess/runtime.go:37-48) with headroom for
# HTTP round-trips and process scheduling.
pa_wait_pane_fragment() {
  local id=$1 fragment=$2 timeout=${3:-8} poll=${4:-1}
  pa_poll "$timeout" "$poll" pa_has_pane_fragment "$id" "$fragment"
}

# pa_wait_attention <id> [timeout-sec] — wait for windowStatus to reach
# "attention" (the field flips once an unresolved ExitPlanMode tool_use is
# observed in the conversation store; see computeWindowStatus /
# FindPendingExitPlanModeID). Returns 1 on timeout instead of exiting.
pa_wait_attention() {
  local id=$1 timeout=${2:-180}
  pa_poll "$timeout" 2 pa_window_status_is "$id" "attention"
}

# pa_card_ids — echo all bdd card ids in the isolated workspace, one per
# line, sorted.
pa_card_ids() {
  sbdd list --all --json 2>/dev/null \
    | python3 -c 'import json,sys
for c in json.load(sys.stdin):
    print(c["id"])' | sort
}

# pa_has_new_card <before-ids-file> — exit 0 once a card id not present in
# before-ids-file exists in the isolated workspace.
pa_has_new_card() {
  comm -13 "$1" <(pa_card_ids) | grep -q .
}

# pa_wait_new_card <before-ids-file> [timeout-sec] — poll until a card id not
# present in before-ids-file appears; echo the new card id and return 0. On
# timeout, return 1 without printing anything (never exits the script — see
# pa_poll).
pa_wait_new_card() {
  local before=$1 timeout=${2:-90}
  pa_poll "$timeout" 2 pa_has_new_card "$before" || return 1
  comm -13 "$before" <(pa_card_ids) | head -1
}

# pa_wait_assistant_turn <cwd> <baseline-epoch-seconds> [timeout-sec] [runtime] —
# poll the real Claude JSONL transcript for cwd (or, for runtime "codex", the
# codex rollout JSONL) until an assistant-type event timestamped at/after
# baseline appears. Mirrors pa_wait_user_turn's project-dir resolution and
# timestamp gating, but matches any assistant turn rather than a specific
# needle. Exit 0 on match, 1 on timeout.
#
# This is the non-vacuous activity proof requested by the orcha-wyjuu7
# review (AC4: prove the Director wasn't left idle, not merely that a card
# happens to exist). It deliberately does NOT use windowStatus="running"
# (computeWindowStatus, internal/webapi/director.go:747): that signal is
# derived from 1s-interval tmux pane-checksum sampling
# (internal/runtime/workmonitor/monitor.go), and empirically, while building
# this harness, a short-lived working burst was observed to fall entirely
# between polls and never register as "running" even though the Director
# was genuinely processing the reminder and went on to create the card. An
# assistant turn actually written to the persisted transcript is a durable
# signal that doesn't depend on sampling cadence — consistent with this
# harness's core principle of asserting against the transcript, not pane
# state.
pa_wait_assistant_turn() {
  local cwd=$1 baseline=$2 timeout=${3:-90} runtime=${4:-claude}
  if [[ "$runtime" == "codex" ]]; then
    pa_codex_wait_assistant_turn "$cwd" "$baseline" "$timeout"
    return
  fi
  local project_dir
  project_dir=$(pa_claude_project_dir "$cwd")
  python3 - "$project_dir" "$baseline" "$timeout" <<'PYEOF'
import glob, json, os, sys, time, datetime

project_dir, baseline, timeout = sys.argv[1], float(sys.argv[2]), float(sys.argv[3])
deadline = time.time() + timeout

def scan():
    for path in glob.glob(os.path.join(project_dir, "*.jsonl")):
        try:
            mtime = os.path.getmtime(path)
        except OSError:
            continue
        if mtime + 1.0 < baseline:
            continue
        try:
            with open(path, encoding="utf-8", errors="ignore") as f:
                for line in f:
                    line = line.strip()
                    if not line:
                        continue
                    try:
                        evt = json.loads(line)
                    except ValueError:
                        continue
                    if evt.get("type") != "assistant":
                        continue
                    ts = evt.get("timestamp")
                    if ts:
                        try:
                            t = datetime.datetime.strptime(ts, "%Y-%m-%dT%H:%M:%S.%fZ") if "." in ts \
                                else datetime.datetime.strptime(ts, "%Y-%m-%dT%H:%M:%SZ")
                            evt_epoch = t.replace(tzinfo=datetime.timezone.utc).timestamp()
                        except ValueError:
                            evt_epoch = None
                        if evt_epoch is not None and evt_epoch < baseline:
                            continue
                    return True
        except OSError:
            continue
    return False

while True:
    if scan():
        sys.exit(0)
    if time.time() >= deadline:
        sys.exit(1)
    time.sleep(0.5)
PYEOF
}

# pa_plan_dialog_marker [runtime] — the primary stable substring
# internal/tuipending/detect.go's planDialogMarkers uses to recognize the
# plan-approval dialog in a captured pane, for the given runtime (default
# claude). Kept as a single source here so both the TUI-scenario wait and the
# dashboard-scenario diagnostic use exactly the string production code
# matches on. The codex marker ("Implement this plan?") is the heading above
# codex's own "1. Yes, implement this plan" / "2. Yes, clear context and
# implement" / "3. No, stay in Plan mode" options (bdd orcha-cqdjrj finding
# F5; internal/tuipending/detect.go planDialogMarkers).
pa_plan_dialog_marker() {
  local runtime=${1:-claude}
  case "$runtime" in
    claude) printf '%s' "Claude has written up a plan and is ready to execute" ;;
    codex) printf '%s' "Implement this plan?" ;;
    *) fail "pa_plan_dialog_marker: unknown runtime '$runtime'" ;;
  esac
}

# pa_has_plan_dialog <session-id> [runtime] — exit 0 once the session's tmux
# pane shows the plan-approval dialog for the given runtime (default claude).
pa_has_plan_dialog() {
  local id=$1 runtime=${2:-claude}
  pa_capture_pane "$id" | grep -qF "$(pa_plan_dialog_marker "$runtime")"
}

# pa_wait_plan_dialog <session-id> [timeout-sec] [runtime] — wait for the
# plan-approval dialog to be visible in the session's tmux pane. Returns 1 on
# timeout instead of exiting (see pa_poll).
#
# Deliberately pane-based rather than windowStatus-based: the TUI-observed
# approval route models a human directly at the terminal, who sees the
# dialog the instant Claude/Codex renders it to the pane. windowStatus="attention"
# depends on internal/directorsess/runtime.go's unresolvedExitPlanModeID,
# which requires the ExitPlanMode tool_use to already be persisted to the
# real transcript — and this harness has observed builds of the
# `claude` CLI where that write is deferred until *after* the dialog is
# answered (see the pa_diagnose_reminder_failure note below and the harness's
# own notes on bdd orcha-6i32dt). A human watching the pane is not waiting on
# that write either, so pane-based detection is the honest model of this
# scenario, independent of that behavior.
pa_wait_plan_dialog() {
  local id=$1 timeout=${2:-180} runtime=${3:-claude}
  pa_poll "$timeout" 1 pa_has_plan_dialog "$id" "$runtime"
}

# pa_claude_project_dir <cwd> — echo the Claude JSONL project directory for
# cwd, using the exact resolution conversation.ClaudeProjectDir uses
# (symlink-resolved cwd, non-alphanumerics replaced with '-', under
# ~/.claude/projects).
pa_claude_project_dir() {
  local cwd=$1
  local resolved
  resolved=$(cd "$cwd" && pwd -P)
  local sanitized
  sanitized=$(printf '%s' "$resolved" | sed 's/[^A-Za-z0-9]/-/g')
  printf '%s/.claude/projects/%s\n' "$HOME" "$sanitized"
}

# pa_wait_user_turn <cwd> <baseline-epoch-seconds> <needle> [timeout-sec]
# [runtime] — poll the real Claude JSONL transcript for cwd (or, for runtime
# "codex", the codex rollout JSONL) until a user-turn event with timestamp >=
# baseline contains needle. Mirrors internal/conversation/jsonl_wait.go's
# WaitForUserTurn (claude) / internal/conversation/codex_jsonl_wait.go's
# WaitForCodexUserTurn (codex) exactly (same project-dir/rollout resolution,
# same per-event timestamp gating, same content shapes), but implemented
# independently in Python so the assertion does not call back into the code
# under test. Exit 0 on match, 1 on timeout.
pa_wait_user_turn() {
  local cwd=$1 baseline=$2 needle=$3 timeout=${4:-90} runtime=${5:-claude}
  if [[ "$runtime" == "codex" ]]; then
    pa_codex_wait_user_turn "$cwd" "$baseline" "$needle" "$timeout"
    return
  fi
  local project_dir
  project_dir=$(pa_claude_project_dir "$cwd")
  python3 - "$project_dir" "$baseline" "$needle" "$timeout" <<'PYEOF'
import glob, json, os, sys, time

project_dir, baseline, needle, timeout = sys.argv[1], float(sys.argv[2]), sys.argv[3], float(sys.argv[4])
deadline = time.time() + timeout

def scan():
    for path in glob.glob(os.path.join(project_dir, "*.jsonl")):
        try:
            mtime = os.path.getmtime(path)
        except OSError:
            continue
        if mtime + 1.0 < baseline:
            continue
        try:
            with open(path, encoding="utf-8", errors="ignore") as f:
                for line in f:
                    line = line.strip()
                    if not line:
                        continue
                    try:
                        evt = json.loads(line)
                    except ValueError:
                        continue
                    if evt.get("type") != "user":
                        continue
                    ts = evt.get("timestamp")
                    if ts:
                        try:
                            import datetime
                            t = datetime.datetime.strptime(ts, "%Y-%m-%dT%H:%M:%S.%fZ") if "." in ts \
                                else datetime.datetime.strptime(ts, "%Y-%m-%dT%H:%M:%SZ")
                            evt_epoch = t.replace(tzinfo=datetime.timezone.utc).timestamp()
                        except ValueError:
                            evt_epoch = None
                        if evt_epoch is not None and evt_epoch < baseline:
                            continue
                    msg = evt.get("message", {})
                    content = msg.get("content", "")
                    text = ""
                    if isinstance(content, str):
                        text = content
                    elif isinstance(content, list):
                        text = "\n".join(b.get("text", "") for b in content if isinstance(b, dict) and b.get("type") == "text")
                    if needle in text:
                        return True
        except OSError:
            continue
    return False

while True:
    if scan():
        sys.exit(0)
    if time.time() >= deadline:
        sys.exit(1)
    time.sleep(0.5)
PYEOF
}

# ---------------------------------------------------------------------------
# Codex rollout JSONL helpers
#
# Unlike Claude's deterministic ~/.claude/projects/<sanitized-cwd> layout, the
# codex rollout file path (~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl) is
# not derivable from cwd and is created on the session's first turn, not at
# launch (bdd orcha-2pe76s pointer notes). Every codex scan below therefore
# re-discovers the matching rollout file(s) on each poll, exactly like
# internal/conversation/codex_jsonl_wait.go's WaitForCodexUserTurn.
# ---------------------------------------------------------------------------

# pa_codex_sessions_root — echo ~/.codex/sessions, matching
# internal/conversation/codex_jsonl.go's codexSessionsRoot() (which always
# uses $HOME, unlike the CODEX_HOME-aware auth.json lookup in pa_codex_home).
pa_codex_sessions_root() {
  printf '%s/.codex/sessions\n' "$HOME"
}

# pa_codex_poll <cwd> <baseline-epoch-seconds> <timeout-sec> <mode> [needle] —
# shared scanner backing pa_codex_wait_user_turn, pa_codex_wait_assistant_turn
# and pa_codex_wait_plan. mode is one of:
#   user_turn       — needle required; echoes nothing, exit 0/1
#   assistant_turn  — echoes nothing, exit 0/1
#   plan_text       — echoes {"id":...,"text":...} for the first codex Plan
#                      event_msg/item_completed item at/after baseline
# Discovery re-runs every poll iteration (session_meta.payload.cwd == cwd,
# mtime >= baseline, scanning today+yesterday UTC) since the rollout file may
# not exist yet — a normal pre-first-write condition, not an error.
pa_codex_poll() {
  local cwd=$1 baseline=$2 timeout=$3 mode=$4 needle=${5:-}
  local root
  root=$(pa_codex_sessions_root)
  python3 - "$root" "$cwd" "$baseline" "$timeout" "$mode" "$needle" <<'PYEOF'
import json, os, sys, time, datetime

root, cwd, baseline, timeout, mode, needle = (
    sys.argv[1], sys.argv[2], float(sys.argv[3]), float(sys.argv[4]), sys.argv[5],
    sys.argv[6] if len(sys.argv) > 6 else "",
)
deadline = time.time() + timeout


def cwd_matches(path):
    try:
        with open(path, encoding="utf-8", errors="ignore") as f:
            line = f.readline()
        meta = json.loads(line)
    except (OSError, ValueError):
        return False
    return meta.get("type") == "session_meta" and meta.get("payload", {}).get("cwd") == cwd


def discover():
    if not root:
        return []
    now = datetime.datetime.utcnow()
    matched = []
    for day in (now, now - datetime.timedelta(days=1)):
        d = os.path.join(root, day.strftime("%Y"), day.strftime("%m"), day.strftime("%d"))
        try:
            names = os.listdir(d)
        except OSError:
            continue
        for name in names:
            if not (name.startswith("rollout-") and name.endswith(".jsonl")):
                continue
            full = os.path.join(d, name)
            try:
                mtime = os.path.getmtime(full)
            except OSError:
                continue
            if mtime + 1.0 < baseline:
                continue
            if not cwd_matches(full):
                continue
            matched.append((full, mtime))
    matched.sort(key=lambda x: x[1])
    return [m[0] for m in matched]


def parse_ts(ts):
    try:
        s = ts.replace("Z", "+00:00")
        return datetime.datetime.fromisoformat(s).timestamp()
    except ValueError:
        return None


def scan_line(top):
    ts = top.get("timestamp")
    if not ts:
        return None
    epoch = parse_ts(ts)
    if epoch is None or epoch < baseline:
        return None

    if mode in ("user_turn", "assistant_turn"):
        if top.get("type") != "response_item":
            return None
        item = top.get("payload", {})
        if item.get("type") != "message":
            return None
        role = item.get("role")
        want_role = "user" if mode == "user_turn" else "assistant"
        if role != want_role:
            return None
        content = item.get("content", [])
        text = "\n".join(
            c.get("text", "") for c in content
            if isinstance(c, dict) and c.get("type") in ("input_text", "output_text", "text")
        )
        if mode == "user_turn" and needle not in text:
            return None
        return text if text else "(empty)"

    if mode == "plan_text":
        if top.get("type") != "event_msg":
            return None
        msg = top.get("payload", {})
        if msg.get("type") != "item_completed":
            return None
        item = msg.get("item", {})
        if item.get("type") != "Plan":
            return None
        return json.dumps({"id": item.get("id", ""), "text": item.get("text", "")})

    return None


def scan_once():
    match = None
    for path in discover():
        try:
            with open(path, encoding="utf-8", errors="ignore") as f:
                for raw in f:
                    raw = raw.strip()
                    if not raw:
                        continue
                    try:
                        top = json.loads(raw)
                    except ValueError:
                        continue
                    result = scan_line(top)
                    if result is not None:
                        match = result  # keep the latest match across files/lines
        except OSError:
            continue
    return match


while True:
    found = scan_once()
    if found is not None:
        print(found)
        sys.exit(0)
    if time.time() >= deadline:
        sys.exit(1)
    time.sleep(0.5)
PYEOF
}

# pa_codex_wait_user_turn <cwd> <baseline> <needle> [timeout-sec] — exit 0
# once a codex response_item user message containing needle lands at/after
# baseline.
pa_codex_wait_user_turn() {
  local cwd=$1 baseline=$2 needle=$3 timeout=${4:-90}
  pa_codex_poll "$cwd" "$baseline" "$timeout" user_turn "$needle" >/dev/null
}

# pa_codex_wait_assistant_turn <cwd> <baseline> [timeout-sec] — exit 0 once a
# codex response_item assistant message lands at/after baseline.
pa_codex_wait_assistant_turn() {
  local cwd=$1 baseline=$2 timeout=${3:-90}
  pa_codex_poll "$cwd" "$baseline" "$timeout" assistant_turn >/dev/null
}

# pa_codex_wait_plan <cwd> <baseline> [timeout-sec] — echo
# {"id":...,"text":...} for the first codex Plan item completed at/after
# baseline (bdd orcha-cqdjrj finding F4: event_msg/item_completed/item.type
# "Plan", item.text is the plan markdown, item.id is stable per turn as
# "<turn_id>-plan"). Returns 1 with no output on timeout.
pa_codex_wait_plan() {
  local cwd=$1 baseline=$2 timeout=${3:-180}
  pa_codex_poll "$cwd" "$baseline" "$timeout" plan_text
}

# pa_codex_latest_rollout <cwd> — echo the newest rollout-*.jsonl file under
# today/yesterday whose session_meta.cwd matches cwd, or empty if none.
# Diagnostic use only (no baseline gating).
pa_codex_latest_rollout() {
  local cwd=$1
  local root
  root=$(pa_codex_sessions_root)
  python3 - "$root" "$cwd" <<'PYEOF'
import json, os, sys, datetime

root, cwd = sys.argv[1], sys.argv[2]
now = datetime.datetime.utcnow()
best, best_mtime = None, -1.0
for day in (now, now - datetime.timedelta(days=1)):
    d = os.path.join(root, day.strftime("%Y"), day.strftime("%m"), day.strftime("%d"))
    try:
        names = os.listdir(d)
    except OSError:
        continue
    for name in names:
        if not (name.startswith("rollout-") and name.endswith(".jsonl")):
            continue
        full = os.path.join(d, name)
        try:
            with open(full, encoding="utf-8", errors="ignore") as f:
                meta = json.loads(f.readline())
        except (OSError, ValueError):
            continue
        if meta.get("type") != "session_meta" or meta.get("payload", {}).get("cwd") != cwd:
            continue
        try:
            mtime = os.path.getmtime(full)
        except OSError:
            continue
        if mtime > best_mtime:
            best_mtime, best = mtime, full
print(best or "")
PYEOF
}

# pa_codex_jsonl_tail <cwd> [lines] — echo the tail of the newest codex
# rollout transcript matching cwd (diagnostic use only).
pa_codex_jsonl_tail() {
  local cwd=$1 lines=${2:-40}
  local latest
  latest=$(pa_codex_latest_rollout "$cwd")
  if [[ -z "$latest" ]]; then
    echo "(no codex rollout transcript found for cwd=$cwd under $(pa_codex_sessions_root))"
    return
  fi
  echo "--- tail of $latest ---"
  tail -n "$lines" "$latest"
}

# pa_capture_pane <session-id> [lines] — echo the tmux pane content for a
# director session's window (diagnostic use only — never the pass/fail
# assertion).
pa_capture_pane() {
  local id=$1 lines=${2:-200}
  local window="director-${id}"
  tmux capture-pane -p -t "${TARGET_SESSION}:${window}" -S "-${lines}" 2>/dev/null \
    || echo "(could not capture pane for ${TARGET_SESSION}:${window})"
}

# pa_jsonl_tail <cwd> [lines] [runtime] — echo the tail of the most recently
# modified JSONL transcript file for cwd (or, for runtime "codex", the newest
# codex rollout transcript matching cwd). Diagnostic use only.
pa_jsonl_tail() {
  local cwd=$1 lines=${2:-40} runtime=${3:-claude}
  if [[ "$runtime" == "codex" ]]; then
    pa_codex_jsonl_tail "$cwd" "$lines"
    return
  fi
  local project_dir
  project_dir=$(pa_claude_project_dir "$cwd")
  local latest
  latest=$(ls -t "${project_dir}"/*.jsonl 2>/dev/null | head -1)
  if [[ -z "$latest" ]]; then
    echo "(no JSONL transcript found under $project_dir)"
    return
  fi
  echo "--- tail of $latest ---"
  tail -n "$lines" "$latest"
}

# pa_composer_text <pane> — echo the trimmed text following the "❯" glyph on
# the Claude composer row within the last 20 non-empty lines of pane, or
# nothing if no composer row is present. Independently reimplements
# ClaudeComposerContent/isComposerLine (internal/tuipending/detect.go) in
# Python rather than calling into the code under test, matching this file's
# existing pattern for pa_wait_user_turn / pa_wait_assistant_turn. Used to
# detect a stray reminder copy left unsubmitted in the composer (the bug
# reported against orcha-hiz5wy).
pa_composer_text() {
  local pane=$1
  python3 -c '
import re, sys
pane = sys.argv[1]
lines = [l.strip() for l in pane.split("\n") if l.strip() != ""][-20:]
menu_re = re.compile(r"^(?:❯\s+|\s+)?(\d+)\.\s+(.+)$")
text = ""
for line in lines:
    if "❯" not in line:
        continue
    if menu_re.match(line):
        continue
    idx = line.index("❯")
    text = line[idx + 1:].strip()
print(text)
' "$pane"
}

# pa_needle_count <pane> <needle> — echo how many times needle occurs as a
# literal substring anywhere in pane (not just the composer row) — used for
# the duplicate-copies assertion (AC5: the field bug left three copies of the
# reminder sitting in the pane).
pa_needle_count() {
  local pane=$1 needle=$2
  python3 -c '
import sys
pane, needle = sys.argv[1], sys.argv[2]
print(pane.count(needle) if needle else 0)
' "$pane" "$needle"
}

# pa_diagnose_reminder_failure <session-id> <cwd> [runtime] [retry-fallback-used] —
# classify and print why the reminder never landed as a JSONL user turn or
# left the composer dirty, distinguishing the failure modes named in the bug
# report (AC5): approval never registered, reminder never typed into the
# pane, reminder typed but never submitted, or delivery only succeeded via
# the 504 + retry-post-approval fallback. Always prints the pane capture and
# JSONL excerpt. retry-fallback-used is "0", "1", or omitted/empty when the
# caller doesn't yet know (e.g. a failure before approve-plan was even
# called) — printed only when non-empty.
pa_diagnose_reminder_failure() {
  local id=$1 cwd=$2 runtime=${3:-claude} retry_fallback_used=${4:-}
  local pane
  pane=$(pa_capture_pane "$id")

  printf '\n--- diagnosis ---\n'
  if [[ -n "$retry_fallback_used" ]]; then
    if [[ "$retry_fallback_used" == "1" ]]; then
      printf 'retry fallback: YES — initial approve-plan returned 504 reminder_not_delivered and\n'
      printf 'the reminder was only delivered via POST retry-post-approval.\n'
    else
      printf 'retry fallback: no — initial approve-plan returned 204 directly.\n'
    fi
  fi
  if printf '%s' "$pane" | grep -qF "$(pa_plan_dialog_marker "$runtime")"; then
    printf 'The plan-approval dialog is visible in the pane but the session never reached\n'
    printf 'windowStatus=attention / the approve-plan API never saw an unresolved plan:\n'
    printf 'approval never registered with orcha. Two known causes seen by this harness:\n'
    printf '  1. orcha-b2zipf: ORCHA_WEB_ADDR carries an unresolved --web-addr (e.g. a\n'
    printf '     literal port 0), breaking the PreToolUse hook that normally synthesizes\n'
    printf '     this row immediately. This harness works around it via pa_free_port —\n'
    printf '     if you see this, check the daemon was started with a concrete port.\n'
    printf '  2. Some `claude` CLI builds do not write the ExitPlanMode tool_use to the\n'
    printf '     JSONL transcript until *after* the dialog is answered, so\n'
    printf '     unresolvedExitPlanModeID (internal/directorsess/runtime.go) finds nothing\n'
    printf '     beforehand even with a healthy PreToolUse hook.\n'
    printf 'Check bdd orcha-b2zipf and any cards linked from bdd orcha-6i32dt before\n'
    printf 'assuming this is a fresh regression.\n'
  elif [[ "$(pa_session_field "$id" planMode)" == "True" || "$(pa_session_field "$id" planMode)" == "true" ]]; then
    printf 'planMode is still true: the approval keystroke/API call itself never registered.\n'
  elif printf '%s' "$pane" | grep -qi "acting as the Director"; then
    printf 'The reminder text is visible in the tmux pane but absent from the JSONL transcript:\n'
    printf 'reminder was typed into the composer but never submitted as a real user turn\n'
    printf '(this is exactly the bug orcha-gt6hvj/orcha-lv3xwg/orcha-6i32dt exist to catch).\n'
  else
    printf 'planMode flipped to false (approval registered) but the reminder text does not\n'
    printf 'appear anywhere in the captured pane: reminder was never typed.\n'
  fi

  printf '\n--- pane capture (%s) ---\n%s\n' "${TARGET_SESSION}:director-${id}" "$pane"
  pa_jsonl_tail "$cwd" 40 "$runtime"
}

# pa_diagnose_toggle_failure <session-id> <what> — print a pane capture plus
# the session's current planMode/windowStatus fields, for the plan-mode
# toggle scenario's failure paths (tests/director_plan_approval_toggle_e2e.sh).
# Unlike pa_diagnose_reminder_failure, this scenario's assertions are about
# the pane footer and the planMode field directly, not the JSONL transcript,
# so there is no transcript excerpt to print.
pa_diagnose_toggle_failure() {
  local id=$1 what=$2
  printf '\n--- diagnosis: %s ---\n' "$what"
  printf 'planMode field: %s\n' "$(pa_session_field "$id" planMode)"
  printf 'windowStatus field: %s\n' "$(pa_session_field "$id" windowStatus)"
  printf '\n--- pane capture (%s) ---\n%s\n' "${TARGET_SESSION}:director-${id}" "$(pa_capture_pane "$id")"
}
