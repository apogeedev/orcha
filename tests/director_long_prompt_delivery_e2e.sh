#!/usr/bin/env bash
# Director long multiline prompt delivery e2e test (bdd orcha-acq2md).
#
# WHY this test exists: a user reported that a multiline Director prompt
# larger than 2,048 bytes (inlinePromptThreshold, internal/tmux/io.go:26) was
# silently split or truncated on its way into the agent TUI — a 5,210-byte,
# 102-line prompt produced a single 89-byte user turn in the real Claude Code
# JSONL transcript containing only the prompt's final line, while orcha's
# Director session store and the messages API both still showed the complete
# intended prompt. Nothing surfaced the loss: orcha reported success and the
# dashboard displayed the full prompt. Card orcha-55bsht (this card's parent)
# fixed the delivery path in internal/tmux/io.go by requesting a bracketed
# tmux paste and by refusing to report success while a folded paste remains
# in the composer, with unit tests pinning the tmux argv and verification
# logic. This script is the end-to-end signal that the real stack — daemon,
# tmux pane, a live `claude` process, the persisted JSONL transcript —
# actually delivers a long multiline prompt as ONE intact user turn, so this
# class of failure cannot silently return.
#
# What it exercises, against an isolated /tmp instance with its own bdd
# workspace and its own tmux session (never the live daemon, never this repo
# as the managed workspace):
#   1. Boot a throwaway orcha daemon with a claude-director agent.
#   2. Generate a prompt comfortably larger than 2,048 bytes and at least 100
#      lines (matching the reported reproduction), carrying a unique HEAD
#      marker near the beginning and a unique TAIL marker on the final line.
#      Two markers, not one: the reported failure delivered ONLY the final
#      line, so a test that checked for a tail marker alone would have passed
#      against the broken code.
#   3. POST /api/director/sessions with plan_mode:false and that prompt — the
#      same route the dashboard uses to create a Director session, which
#      synchronously spawns the tmux window and delivers the kickoff prompt
#      via the exact tmux.SendPrompt path orcha-55bsht fixed.
#   4. Assert against the session's real, persisted Claude JSONL transcript
#      (never pane text, never GET /api/director/sessions/{id}/messages —
#      that route renders orcha's own synthetic director_sessions row, so it
#      shows the intended prompt whether or not the runtime ever received
#      it) that EXACTLY ONE user turn contains BOTH the HEAD and TAIL
#      markers AND that turn's body is byte-for-byte the full generated
#      prompt, and that the prompt produced no other new user turn. Counting
#      turns, not just searching them, catches a split-into-many-turns
#      failure as well as a truncation failure; comparing the full body (not
#      just the two boundary markers) catches a delivery that keeps both
#      boundary lines intact but drops, reorders, or corrupts marker-free
#      filler lines in between.
#   5. Tear down: kill the daemon, kill the throwaway tmux session, remove
#      temp state.
#
# On failure, prints a diagnosis distinguishing "prompt never delivered" /
# "prompt split across multiple turns" / "only the tail arrived" (or "only
# the head arrived") / "prompt corrupted" (both markers present but the body
# doesn't match the full generated prompt), plus a pane capture and the tail
# of the relevant JSONL file.
#
# Requirements: bdd, tmux, git, curl, python3, go (unless ORCHA_BIN is set),
# and a working `claude` CLI login. Missing claude skips the test cleanly.
#
# Expected duration: under a minute — this only exercises kickoff delivery,
# not plan formulation or approval.
#
# Run: bash tests/director_long_prompt_delivery_e2e.sh
#
# Environment overrides:
#   ORCHA_BIN          path to a pre-built orcha binary
#   LLAMA_URL          llm.base-url (default: http://127.0.0.1:8083)
#   CLASSIFIER_MODEL   llm.model for the classifier (default: gemma-4-e4b)
#   KEEP               set to 1 to skip teardown (useful for debugging)
#   DELIVERY_TIMEOUT   seconds to wait for the marked user turn(s) to appear
#                      in the JSONL transcript (default 60)
#   SETTLE_SECONDS     quiet period after the first marked turn appears,
#                      before the transcript is scored (default 5) — gives a
#                      split delivery time to write its later fragments
#                      instead of racing a read against them

set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"
# shellcheck source=lib/director_plan_approval.sh
source "${REPO_ROOT}/tests/lib/director_plan_approval.sh"

# claude_trust_dir <dir> — pre-accept Claude Code's "Is this a project you
# trust?" dialog for dir (symlink-resolved absolute path, e.g. via
# pa_resolved_dir) by adding a minimal {"hasTrustDialogAccepted": true} entry
# to the real ~/.claude.json (the same config file Claude Code itself reads
# and writes; there is no per-instance override — CLAUDE_CONFIG_DIR relocates
# the *whole* config, including onboarding/theme state, which would trade one
# blocking first-run dialog for another).
#
# Without this, every run against a fresh /tmp project directory hangs:
# Claude Code shows this dialog specifically for directories that are git
# repositories (verified live while building this harness — bdd
# orcha-acq2md), which orcha_smoke.sh's smoke_orcha_init always creates, and
# waitForReadyRuntime's IsReady check (claudeBannerMarker + claudeInputMarker)
# never matches while the dialog is showing, exhausting directorReadyTimeout
# (10s) every time.
#
# A no-op (leaving CLAUDE_TRUST_ADDED at its previous value) if dir is already
# trusted, so claude_untrust_dir never removes a human's pre-existing trust
# entry. Sets CLAUDE_TRUST_ADDED=1 when it adds one, for claude_untrust_dir to
# consume.
#
# ~/.claude.json is a live, frequently-written file: any real claude process
# on the machine (this very session included) periodically rewrites it (usage
# stats, lastCost, ...), so a naive read/modify/write here can silently lose
# either this edit or a concurrent one. Both helpers use a compare-and-swap
# retry loop keyed on mtime+size (good enough to detect a concurrent write
# without needing a lock this script doesn't own) and write atomically via a
# temp file + rename.
claude_json_cas() {
  local cfg=$1 mode=$2 dir=$3
  python3 - "$cfg" "$mode" "$dir" <<'PYEOF'
import json, os, sys, time

cfg, mode, dir_ = sys.argv[1], sys.argv[2], sys.argv[3]

for attempt in range(20):
    try:
        st_before = os.stat(cfg)
    except OSError:
        print("error:stat")
        sys.exit(1)
    try:
        with open(cfg, encoding="utf-8") as f:
            data = json.load(f)
    except (OSError, ValueError):
        print("error:read")
        sys.exit(1)

    projects = data.setdefault("projects", {})
    if mode == "trust":
        if dir_ in projects and projects[dir_].get("hasTrustDialogAccepted"):
            print("noop")
            sys.exit(0)
        projects.setdefault(dir_, {})["hasTrustDialogAccepted"] = True
    else:
        if dir_ not in projects:
            print("noop")
            sys.exit(0)
        del projects[dir_]

    tmp = cfg + ".orcha-e2e-tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(data, f)
    try:
        st_check = os.stat(cfg)
    except OSError:
        os.remove(tmp)
        print("error:stat")
        sys.exit(1)
    if (st_check.st_mtime_ns, st_check.st_size) != (st_before.st_mtime_ns, st_before.st_size):
        # Someone else wrote cfg between our read and our write — the file
        # we based this edit on is stale. Discard our draft and retry against
        # a fresh read rather than clobbering their write.
        os.remove(tmp)
        time.sleep(0.05 * (attempt + 1))
        continue
    os.replace(tmp, cfg)
    print("done")
    sys.exit(0)

print("error:contended")
sys.exit(1)
PYEOF
}

CLAUDE_TRUST_ADDED=0
claude_trust_dir() {
  local dir=$1
  local cfg="$HOME/.claude.json"
  [[ -f "$cfg" ]] || { note "claude: no $cfg found — skipping pre-trust"; return; }
  local result
  result=$(claude_json_cas "$cfg" trust "$dir") || fail "claude_trust_dir: failed to update $cfg ($result)"
  if [[ "$result" == "done" ]]; then
    CLAUDE_TRUST_ADDED=1
    note "claude: added a throwaway trust entry for $dir to $cfg"
  else
    note "claude: $dir already trusted in $cfg — leaving as-is"
  fi
}

# claude_untrust_dir <dir> — remove the trust entry claude_trust_dir added, if
# any. No-op if claude_trust_dir found dir already trusted
# (CLAUDE_TRUST_ADDED=0).
#
# claude_json_cas's mtime+size check only guards the read/write window of a
# single call — it cannot see a write that lands *after* this call's rename
# (e.g. a concurrent claude process flushing its own usage stats moments
# later from a copy it read before our delete, silently resurrecting the
# entry it still had in memory). Re-verify after the fact and retry a few
# times to close most of that window; a throwaway /tmp path that still slips
# through is low-consequence (it names a directory that no longer exists and
# whose timestamped name is never reused), so this stays a best-effort
# cleanup rather than something worth a real file lock the actual `claude`
# binary wouldn't honor anyway.
claude_untrust_dir() {
  local dir=$1
  [[ "$CLAUDE_TRUST_ADDED" == "1" ]] || return 0
  local cfg="$HOME/.claude.json"
  [[ -f "$cfg" ]] || return 0
  local attempt
  for attempt in 1 2 3 4 5; do
    local result
    result=$(claude_json_cas "$cfg" untrust "$dir") || {
      note "claude: WARNING: failed to remove the throwaway trust entry for $dir from $cfg ($result) — remove it by hand"
      return 0
    }
    if ! python3 -c '
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    data = json.load(f)
sys.exit(0 if sys.argv[2] in data.get("projects", {}) else 1)
' "$cfg" "$dir"; then
      note "claude: removed the throwaway trust entry for $dir from $cfg"
      return 0
    fi
    # Still present: a concurrent writer re-added it after our delete landed.
    sleep 0.2
  done
  note "claude: WARNING: $dir still trusted in $cfg after ${attempt} attempts (a concurrent claude process keeps re-writing it) — remove it by hand"
}

LLAMA_URL=${LLAMA_URL:-http://127.0.0.1:8083}
CLASSIFIER_MODEL=${CLASSIFIER_MODEL:-gemma-4-e4b}
KEEP=${KEEP:-0}
DELIVERY_TIMEOUT=${DELIVERY_TIMEOUT:-60}
SETTLE_SECONDS=${SETTLE_SECONDS:-5}

smoke_init longprompt

smoke_cleanup_extra() {
  claude_untrust_dir "${PROJECT_DIR_RESOLVED:-$PROJECT_DIR}"
  rm -f "${PROMPT_FILE:-}" "${PAYLOAD_FILE:-}" "${RESP_FILE:-}" 2>/dev/null || true
}
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git curl python3

if ! command -v claude >/dev/null 2>&1; then
  skip "claude CLI not found on PATH — install/login claude to run this test"
fi
note "claude found: $(command -v claude)"

# `claude auth status --json` is non-interactive and reports {"loggedIn": ...}
# without ever spawning a TUI. A logged-out CLI is present on PATH but any
# director session it spawns will hang until directorReadyTimeout instead of
# ever reaching the TUI banner, so check login state here rather than letting
# that manifest as a confusing downstream timeout.
AUTH_STATUS_JSON=$(claude auth status --json 2>/dev/null || true)
if ! printf '%s' "$AUTH_STATUS_JSON" | python3 -c 'import json,sys; sys.exit(0 if json.load(sys.stdin).get("loggedIn") else 1)' 2>/dev/null; then
  skip "claude CLI is not logged in — run 'claude auth login' to run this test"
fi
note "claude is logged in"

smoke_build_orcha

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR"
# ---------------------------------------------------------------------------
smoke_orcha_init
smoke_conventions_rune "Throwaway conventions for the director long-prompt-delivery e2e test."
pa_write_config claude

# PROJECT_DIR is a fresh git repository (smoke_orcha_init) — Claude Code
# shows its "trust this folder?" dialog for exactly that case (see
# claude_trust_dir's doc comment) and the daemon has no way to answer it, so
# every director session spawn would otherwise exhaust directorReadyTimeout.
PROJECT_DIR_RESOLVED=$(pa_resolved_dir "$PROJECT_DIR")
claude_trust_dir "$PROJECT_DIR_RESOLVED"

# ---------------------------------------------------------------------------
step "start 'orcha daemon --web-addr 127.0.0.1:<port>' in detached tmux session"
# ---------------------------------------------------------------------------
smoke_start_daemon

poll_until 15 1 "GET /api/director/configs to return 200" \
  bash -c "curl -fsS -m 3 '${API_BASE}/api/director/configs' >/dev/null"
note "API is up"

# ---------------------------------------------------------------------------
step "generate a long multiline prompt with unique HEAD/TAIL markers"
# ---------------------------------------------------------------------------
HEAD_MARKER="ORCHA-E2E-HEAD-${TS//[^A-Za-z0-9]/-}"
TAIL_MARKER="ORCHA-E2E-TAIL-${TS//[^A-Za-z0-9]/-}"

PROMPT_FILE=$(mktemp)
python3 - "$HEAD_MARKER" "$TAIL_MARKER" >"$PROMPT_FILE" <<'PYEOF'
import sys
head, tail = sys.argv[1], sys.argv[2]
lines = [
    "HEAD-MARKER: " + head,
    "This is an automated end-to-end regression test for long multiline",
    "Director prompt delivery (bdd orcha-acq2md). Do not treat this as a",
    "real instruction beyond acknowledging it briefly; do not run any tools.",
]
for i in range(1, 101):
    lines.append("filler line %04d: %s" % (i, "x" * 40))
lines.append("TAIL-MARKER: " + tail)
sys.stdout.write("\n".join(lines) + "\n")
PYEOF

PROMPT_BYTES=$(wc -c <"$PROMPT_FILE" | tr -d ' ')
PROMPT_LINES=$(wc -l <"$PROMPT_FILE" | tr -d ' ')
note "generated prompt: ${PROMPT_BYTES} bytes, ${PROMPT_LINES} lines"
(( PROMPT_BYTES > 2048 )) \
  || fail "generated prompt is only ${PROMPT_BYTES} bytes — must exceed inlinePromptThreshold (2048) to exercise the paste-buffer path"
(( PROMPT_LINES >= 100 )) \
  || fail "generated prompt is only ${PROMPT_LINES} lines — must be at least 100 to match the reported reproduction"

# ---------------------------------------------------------------------------
step "create director session (plan_mode:false) with the long prompt"
# ---------------------------------------------------------------------------
CARD_LABEL="e2e-long-prompt-${TS}"
PAYLOAD_FILE=$(mktemp)
python3 - "$CARD_LABEL" "$PROMPT_FILE" >"$PAYLOAD_FILE" <<'PYEOF'
import json, sys
label, prompt_path = sys.argv[1], sys.argv[2]
with open(prompt_path, encoding="utf-8") as f:
    prompt = f.read()
json.dump({
    "agent_name": "claude-director",
    "plan_mode": False,
    "label": label,
    "prompt": prompt,
}, sys.stdout)
PYEOF

# Sub-second precision (see pa_now_epoch's doc comment in
# tests/lib/director_plan_approval.sh): a whole-second baseline can be
# satisfied by an unrelated event emitted in the same wall-clock second.
BASELINE_EPOCH=$(pa_now_epoch)

RESP_FILE=$(mktemp)
# -m 60: directorCreateSessionHandler spawns the tmux window and delivers the
# kickoff prompt synchronously (Runtime.Spawn) before responding — a short
# curl timeout here would misreport a slow-but-healthy paste delivery as a
# connectivity failure.
CREATE_STATUS=$(curl -sS -m 60 \
  -X POST \
  -H "Content-Type: application/json" \
  --data @"$PAYLOAD_FILE" \
  -o "$RESP_FILE" \
  -w '%{http_code}' \
  "${API_BASE}/api/director/sessions") || fail "curl POST /api/director/sessions failed"
CREATE_BODY=$(cat "$RESP_FILE")
[[ "$CREATE_STATUS" == "201" ]] \
  || { printf 'HTTP %s: %s\n' "$CREATE_STATUS" "$CREATE_BODY" >&2; tail -30 "$DAEMON_LOG" >&2; fail "POST /api/director/sessions returned HTTP $CREATE_STATUS, want 201"; }
SESSION_ID=$(python3 -c 'import json,sys; print(json.loads(sys.stdin.read())["id"])' <<<"$CREATE_BODY") \
  || fail "could not parse session id from response: $CREATE_BODY"
[[ -n "$SESSION_ID" ]] || fail "session id is empty"
note "session: $SESSION_ID (label: $CARD_LABEL)"

# ---------------------------------------------------------------------------
step "assert exactly one intact JSONL user turn carries the full prompt"
# ---------------------------------------------------------------------------
# Deliberately reads the persisted Claude JSONL transcript, never the tmux
# pane and never GET /api/director/sessions/{id}/messages — see the header
# comment. Waits for at least one marked turn to appear, then a quiet
# SETTLE_SECONDS window (a split delivery writes its later fragments some
# time after the first one lands), then scores the full set of turns that
# mention either marker: pass only if there is exactly one such turn, it
# contains both markers, AND its body is byte-for-byte the full generated
# prompt (not just the two boundary markers). A HEAD/TAIL-only check would
# pass a delivery that keeps both boundary lines but drops or reorders
# marker-free filler lines in between, so the whole prompt body is compared
# verbatim (mod leading/trailing whitespace) against what was sent.
PROJECT_JSONL_DIR=$(pa_claude_project_dir "$PROJECT_DIR")

SCAN_RESULT=$(python3 - "$PROJECT_JSONL_DIR" "$BASELINE_EPOCH" "$HEAD_MARKER" "$TAIL_MARKER" "$DELIVERY_TIMEOUT" "$SETTLE_SECONDS" "$PROMPT_FILE" <<'PYEOF'
import glob, json, os, sys, time, datetime

project_dir, baseline, head, tail, timeout, settle, prompt_path = (
    sys.argv[1], float(sys.argv[2]), sys.argv[3], sys.argv[4],
    float(sys.argv[5]), float(sys.argv[6]), sys.argv[7],
)
with open(prompt_path, encoding="utf-8") as f:
    full_prompt = f.read().strip()


def parse_ts(ts):
    try:
        fmt = "%Y-%m-%dT%H:%M:%S.%fZ" if "." in ts else "%Y-%m-%dT%H:%M:%SZ"
        return datetime.datetime.strptime(ts, fmt).replace(
            tzinfo=datetime.timezone.utc).timestamp()
    except ValueError:
        return None


def event_text(evt):
    msg = evt.get("message", {})
    content = msg.get("content", "")
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "\n".join(
            b.get("text", "") for b in content
            if isinstance(b, dict) and b.get("type") == "text"
        )
    return ""


def marked_turns():
    turns = []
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
                        epoch = parse_ts(ts)
                        if epoch is not None and epoch < baseline:
                            continue
                    text = event_text(evt)
                    if head in text or tail in text:
                        turns.append(text)
        except OSError:
            continue
    return turns


deadline = time.time() + timeout
last_count = 0
stable_since = None
turns = []
while True:
    turns = marked_turns()
    if len(turns) > 0:
        if len(turns) != last_count:
            last_count = len(turns)
            stable_since = time.time()
        elif stable_since is not None and time.time() - stable_since >= settle:
            break
    if time.time() >= deadline:
        break
    time.sleep(0.5)

both = [t for t in turns if head in t and tail in t]
head_only = [t for t in turns if head in t and tail not in t]
tail_only = [t for t in turns if tail in t and head not in t]
intact = [t for t in both if t.strip() == full_prompt]

ok = len(turns) == 1 and len(both) == 1 and len(intact) == 1
result = {
    "ok": ok,
    "total_marked_turns": len(turns),
    "both_markers_turns": len(both),
    "head_only_turns": len(head_only),
    "tail_only_turns": len(tail_only),
    "intact_turns": len(intact),
}
print(json.dumps(result))
sys.exit(0 if ok else 1)
PYEOF
) || SCAN_FAILED=1

note "transcript scan: $SCAN_RESULT"

if [[ "${SCAN_FAILED:-0}" == "1" ]]; then
  TOTAL=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["total_marked_turns"])' "$SCAN_RESULT" 2>/dev/null || echo "?")
  BOTH=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["both_markers_turns"])' "$SCAN_RESULT" 2>/dev/null || echo "?")
  HEAD_ONLY=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["head_only_turns"])' "$SCAN_RESULT" 2>/dev/null || echo "?")
  TAIL_ONLY=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["tail_only_turns"])' "$SCAN_RESULT" 2>/dev/null || echo "?")
  INTACT=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["intact_turns"])' "$SCAN_RESULT" 2>/dev/null || echo "?")

  printf '\n--- diagnosis ---\n' >&2
  if [[ "$TOTAL" == "0" ]]; then
    printf 'prompt never delivered: no JSONL user turn since the baseline mentions either marker.\n' >&2
  elif (( TOTAL > 1 )); then
    printf 'prompt split across multiple turns: %s separate user turns mention a marker (want exactly 1).\n' "$TOTAL" >&2
  elif [[ "$TAIL_ONLY" == "1" ]]; then
    printf 'only the tail arrived: the single marked user turn has the TAIL marker but not the HEAD\n' >&2
    printf 'marker — this is exactly the reported truncation bug (a 5-KB prompt collapsing to its\n' >&2
    printf 'final line).\n' >&2
  elif [[ "$HEAD_ONLY" == "1" ]]; then
    printf 'only the head arrived: the single marked user turn has the HEAD marker but not the TAIL\n' >&2
    printf 'marker.\n' >&2
  elif [[ "$BOTH" == "1" && "$INTACT" == "0" ]]; then
    printf 'prompt corrupted: the single marked user turn has BOTH boundary markers, but its body is\n' >&2
    printf 'not byte-for-byte the full generated prompt — one or more marker-free filler lines were\n' >&2
    printf 'dropped, reordered, or altered in transit even though the HEAD/TAIL markers themselves\n' >&2
    printf 'survived.\n' >&2
  else
    printf 'unexpected scan result: %s\n' "$SCAN_RESULT" >&2
  fi

  printf '\n--- pane capture (%s) ---\n%s\n' "${TARGET_SESSION}:director-${SESSION_ID}" "$(pa_capture_pane "$SESSION_ID")" >&2
  pa_jsonl_tail "$PROJECT_DIR" 60 >&2
  tail -30 "$DAEMON_LOG" >&2
  fail "prompt was not delivered as exactly one intact JSONL user turn matching the full generated prompt"
fi

note "confirmed: exactly one JSONL user turn carries the complete generated prompt (HEAD marker, all filler lines, and TAIL marker), no other marked turn"

# ---------------------------------------------------------------------------
step "done"
# ---------------------------------------------------------------------------
printf '\nDIRECTOR LONG PROMPT DELIVERY E2E OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
