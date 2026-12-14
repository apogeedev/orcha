#!/usr/bin/env bash
# Director plan-mode codex kickoff delivery + collaboration-mode e2e test
# (bdd orcha-3oq2rg, bdd orcha-woyehf).
#
# WHY this test exists: a user reported that a plan-mode codex-director
# session's combined kickoff -- the ~11 KB embedded Director preamble plus
# the user's initial request (internal/directorsess/runtime.go spawnCodex,
# codexKickoff := rolePrompt + "\n\n---\n\n" + initialPrompt) -- was delivered
# as an UNBRACKETED tmux paste: tmux converts linefeeds to carriage returns
# without -p, so codex treated every line as a separate submission (100+ user
# turns in the rollout JSONL, the real request left folded and unsubmitted in
# the composer), while orcha reported success anyway. That root cause was
# fixed by bdd orcha-55bsht (paste-buffer -p + a bracketed-paste guard,
# checkBracketedPaste, internal/tmux/io.go:410) and bdd orcha-atloz2 (fixed
# the guard's tmux format-variable typo). This script is the end-to-end
# signal that the real stack -- daemon, tmux pane, a live `codex` process
# already in Plan collaboration mode, the persisted rollout JSONL -- actually
# delivers the combined preamble+prompt kickoff as ONE intact user turn on a
# build containing those fixes, so this class of failure cannot silently
# return on the plan-mode codex path specifically (bdd orcha-acq2md already
# covers the structurally different claude-director, plan_mode:false path).
#
# WHY the collaboration-mode assertion exists (bdd orcha-woyehf): the same
# bug report that motivated the parent fix (bdd orcha-bnzdvn) showed a
# session where orcha recorded planMode:true while the Codex rollout proved
# the FIRST turn actually started with "collaboration_mode_kind":"default"
# -- the plan text was delivered as an ordinary final answer: no "Plan
# proposed" banner, no Accept/Reject controls, while the session still
# claimed planMode:true. Delivery alone cannot catch that class of bug, so
# this script additionally asserts that the FIRST event_msg task_started
# event since the capture baseline -- i.e. the kickoff turn -- carries
# payload.collaboration_mode_kind == "plan". Rollout lines look like:
#   {"timestamp":"...","ordinal":1,"type":"event_msg","payload":{"type":
#    "task_started","turn_id":"...","collaboration_mode_kind":"default"}}
# task_started is per-turn, which pins the assertion to the kickoff turn
# rather than to session-level state that may change later: a later turn
# that happens to run in plan mode does not satisfy it. And the evidence
# must be the rollout, never orcha's own planMode flag (the field under
# suspicion cannot validate itself) and never the pane (footer redraws race
# pane sampling) -- the same authoritative-evidence reasoning that keeps the
# delivery assertions off GET /api/director/sessions/{id}/messages below.
#
# Why extended in place rather than as a sibling script (orcha-woyehf): the
# mode assertion is about the SAME kickoff turn this script already
# validates -- delivery integrity and the turn's collaboration mode are two
# facets of one first turn -- and it reuses this script's session, capture
# baseline, rollout discovery, wait/settle window and teardown. A sibling
# would pay a second full isolated-daemon + codex spawn for the same turn
# and risk the two scripts' baselines drifting apart.
#
# What it exercises, against an isolated /tmp instance with its own bdd
# workspace and its own tmux session (never the live daemon, never this repo
# as the managed workspace):
#   1. Boot a throwaway orcha daemon with a codex-director agent.
#   2. POST /api/director/sessions with plan_mode:true and a prompt carrying
#      a unique INITIAL marker -- the same route the dashboard uses, which
#      synchronously: launches codex bare, enters Plan collaboration mode via
#      BTab (enterPlanModeWithVerification, re-verified immediately before the
#      kickoff by the parent card's pre-kickoff recheck), then delivers
#      sysPrompt+"\n\n---\n\n"+initialPrompt through the exact
#      tmux.SendPrompt -> sendViaBuffer -> checkBracketedPaste -> paste-buffer
#      path orcha-55bsht fixed (runtime.go:1599), and finally proves the
#      turn's mode from the ingested rollout (confirmCodexPlanModeProof),
#      recovering once and failing the spawn on a proven Default-mode turn.
#   3. Assert against the session's real, persisted codex rollout JSONL
#      transcript (never pane text, never GET
#      /api/director/sessions/{id}/messages -- that route renders orcha's own
#      synthetic director_sessions row, so it shows the intended prompt
#      whether or not codex ever received it) that exactly one user turn
#      since baseline contains BOTH a Director-preamble marker (a fixed,
#      distinctive line from the embedded prompts/director.md, verified
#      unique in that file at run time) AND the unique INITIAL marker, and
#      that turn's body is byte-for-byte the full expected kickoff string
#      (preamble + separator + prompt + the session's trailing
#      "<!-- orcha:<session id> -->" line) -- not just the two markers. Also
#      asserts no other user turn since baseline is a strict single-line
#      fragment of the preamble (the reported symptom: the preamble split
#      into one rollout turn per line), AND that the FIRST event_msg
#      task_started event since baseline -- the kickoff turn -- carries
#      payload.collaboration_mode_kind == "plan" (the orcha-woyehf
#      assertion; a "default" value, or a task_started with no readable
#      collaboration_mode_kind, fails the test).
#   4. Tear down: kill the daemon, kill the throwaway tmux session, remove
#      temp state, revert the throwaway codex trust entry.
#
# On failure, prints a diagnosis distinguishing "kickoff never delivered" /
# "the first turn ran in Default mode" (or "mode could not be proven" --
# which includes the zero-task_started case: even when the delivery evidence
# looks intact, zero task_started events since the baseline means no mode
# evidence at all, and missing evidence fails rather than passing silently) /
# "kickoff split across multiple turns" / "only the preamble arrived" (or
# "only the initial prompt arrived") / "kickoff corrupted" (both markers
# present but the body doesn't match byte-for-byte), plus a pane capture and
# the tail of the relevant rollout JSONL. A reader can therefore tell "the
# first turn ran in Default mode" apart from "the kickoff never arrived" and
# from "the kickoff was split across turns".
#
# Session-creation retry policy (reassessed for bdd orcha-bnzdvn / bdd
# orcha-woyehf). The POST /api/director/sessions loop classifies failures:
#
#   RETRYABLE -- the ONLY retried case: "plan mode not confirmed after N
#     BTab attempts" (modeVerificationError). Entering Plan collaboration
#     mode is a separate, pre-kickoff code path (enterPlanModeWithVerification
#     -- BTab keystrokes racing codex's footer redraw latency; see the AC2
#     notes on bdd orcha-3oq2rg; the parent card hardened the readiness gate
#     and added an acknowledgement window + pre-kickoff recheck but left this
#     error's wording unchanged). When it fires, no kickoff was delivered and
#     no turn ever started, so a retry cannot mask a delivery or
#     collaboration-mode failure.
#
#   FATAL -- "codex kickoff turn confirmed in ... collaboration mode after
#     plan-mode entry and recovery" (codexDefaultModeError, HTTP 500): the
#     rollout PROVED the first turn ran in Default mode and orcha's single
#     in-process recovery did not fix it. This is exactly the condition bdd
#     orcha-woyehf AC3 makes loud -- a proven wrong-mode first turn is a hard
#     product failure, and retrying it would retry the bug away. This branch
#     is checked BEFORE the retryable one so a proven-default spawn can never
#     be retried, even if the two messages ever drift into overlapping text.
#
#   FATAL -- the bracketed-paste guard rejection ("bracketed-paste mode not
#     enabled" / "bracket_paste_flag"): the orcha-55bsht guard refusing the
#     kickoff outright is a genuine product finding, never retried.
#
#   FATAL -- anything else (unknown 5xx, timeouts, malformed responses).
#
# Note on the parent card's recovery path: if the first turn runs in Default
# mode and orcha's one recovery attempt SUCCEEDS, the POST returns 201 and
# the rollout ends up with the kickoff delivered twice (the aborted
# Default-mode turn plus the recovery re-send). The mode assertion still
# fails that run -- the FIRST task_started is "default", and a later plan-mode
# turn does not count -- and the diagnosis layer gives the mode story
# precedence over the "split across turns" delivery story so the reader sees
# why. On a healthy build neither recovery nor any retry is needed (the
# first turn runs in Plan mode and the first task_started says "plan").
#
# Requirements: bdd, tmux, git, curl, python3, go (unless ORCHA_BIN is set),
# and a working, authenticated `codex` CLI. A missing `codex` binary or
# missing ~/.codex/auth.json (or $CODEX_HOME/auth.json) skips the test
# cleanly.
#
# Expected duration: under two minutes on a healthy build -- this only
# exercises kickoff delivery and mode proof, not plan approval or
# implementation.
#
# Run: bash tests/director_plan_mode_codex_kickoff_delivery_e2e.sh
#
# Environment overrides:
#   ORCHA_BIN          path to a pre-built orcha binary
#   LLAMA_URL          llm.base-url (default: http://127.0.0.1:8083)
#   CLASSIFIER_MODEL   llm.model for the classifier (default: gemma-4-e4b)
#   KEEP               set to 1 to skip teardown (useful for debugging)
#   CREATE_RETRIES     total POST /api/director/sessions attempts; ONLY the
#                       pre-kickoff "plan mode not confirmed after N BTab
#                       attempts" footer-timing flake is retried -- a proven
#                       Default-mode first turn is fatal (see the retry-policy
#                       paragraph above) (default 3)
#   DELIVERY_TIMEOUT   seconds to wait for the marked user turn(s) to appear
#                       in the rollout JSONL (default 60)
#   SETTLE_SECONDS     quiet period after the first marked turn appears,
#                      before the transcript is scored (default 5) -- gives a
#                      split delivery time to write its later fragments
#                      instead of racing a read against them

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
CREATE_RETRIES=${CREATE_RETRIES:-3}
DELIVERY_TIMEOUT=${DELIVERY_TIMEOUT:-60}
SETTLE_SECONDS=${SETTLE_SECONDS:-5}

smoke_init codexkickoff

smoke_cleanup_extra() {
  [[ -n "${RESOLVED_PROJECT_DIR:-}" ]] && pa_codex_untrust_dir "$RESOLVED_PROJECT_DIR"
  rm -f "${PAYLOAD_FILE:-}" "${RESP_FILE:-}" "${EXPECTED_FILE:-}" 2>/dev/null || true
}
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git curl python3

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
smoke_conventions_rune "Throwaway conventions for the director plan-mode codex kickoff-delivery e2e test."
pa_write_config codex

RESOLVED_PROJECT_DIR=$(pa_resolved_dir "$PROJECT_DIR")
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
step "compute the expected kickoff body and its two markers"
# ---------------------------------------------------------------------------
# PREAMBLE_MARKER: a fixed, distinctive line from the embedded Director
# preamble (internal/prompts/embedded/director.md, kept in sync with
# prompts/director.md by go:generate) — verified unique in that file so a
# match against it in the rollout can only mean the real preamble arrived,
# not a coincidence.
PREAMBLE_SRC="${REPO_ROOT}/prompts/director.md"
[[ -f "$PREAMBLE_SRC" ]] || fail "preamble source not found: $PREAMBLE_SRC"
PREAMBLE_MARKER="## First visible token"
OCCURRENCES=$(grep -cF "$PREAMBLE_MARKER" "$PREAMBLE_SRC")
[[ "$OCCURRENCES" == "1" ]] \
  || fail "PREAMBLE_MARKER '$PREAMBLE_MARKER' occurs $OCCURRENCES times in $PREAMBLE_SRC, want exactly 1"
note "preamble marker (unique in $PREAMBLE_SRC): $PREAMBLE_MARKER"

INITIAL_MARKER="ORCHA-E2E-KICKOFF-${TS//[^A-Za-z0-9]/-}"

CARD_LABEL="e2e-codex-kickoff-${TS}"
INITIAL_PROMPT="This is an automated end-to-end regression test for plan-mode codex Director kickoff delivery (bdd orcha-3oq2rg), marker ${INITIAL_MARKER}. Do not treat this as a real instruction beyond a brief acknowledgement; do not run any tools, do not create any bdd cards, do not ask clarifying questions. Just propose a plan whose only step is to reply with the text \"${CARD_LABEL} acknowledged\" and stop."

# EXPECTED_BODY mirrors spawnCodex's codexKickoff construction exactly
# (runtime.go: rolePrompt is prompts.Director without trailing newlines;
# codexKickoff := rolePrompt + "\n\n---\n\n" + initialPrompt + "\n\n" +
# session marker) so the byte-for-byte comparison below tracks production, not
# a hand-copied assumption. The marker names the session ID, so it is appended
# once the session exists.
EXPECTED_FILE=$(mktemp)
python3 - "$PREAMBLE_SRC" "$INITIAL_PROMPT" >"$EXPECTED_FILE" <<'PYEOF'
import sys
preamble_path, initial_prompt = sys.argv[1], sys.argv[2]
with open(preamble_path, encoding="utf-8") as f:
    preamble = f.read().rstrip("\n")
sys.stdout.write(preamble + "\n\n---\n\n" + initial_prompt)
PYEOF
EXPECTED_BYTES=$(wc -c <"$EXPECTED_FILE" | tr -d ' ')
note "expected kickoff body: ${EXPECTED_BYTES} bytes"
(( EXPECTED_BYTES > 2048 )) \
  || fail "expected kickoff body is only ${EXPECTED_BYTES} bytes — must exceed inlinePromptThreshold (2048) to exercise the paste-buffer path"

# ---------------------------------------------------------------------------
step "create plan-mode director session (codex-director); only the pre-kickoff BTab flake is retryable"
# ---------------------------------------------------------------------------
PAYLOAD_FILE=$(mktemp)
python3 - "$CARD_LABEL" "$INITIAL_PROMPT" >"$PAYLOAD_FILE" <<'PYEOF'
import json, sys
label, prompt = sys.argv[1], sys.argv[2]
json.dump({
    "agent_name": "codex-director",
    "plan_mode": True,
    "label": label,
    "prompt": prompt,
}, sys.stdout)
PYEOF

SESSION_ID=""
CREATE_BODY=""
BASELINE_EPOCH=""
for attempt in $(seq 1 "$CREATE_RETRIES"); do
  # Sub-second precision (see pa_now_epoch's doc comment): a whole-second
  # baseline can be satisfied by an unrelated event emitted in the same
  # wall-clock second as session creation.
  BASELINE_EPOCH=$(pa_now_epoch)
  RESP_FILE=$(mktemp)
  CREATE_STATUS=$(curl -sS -m 60 \
    -X POST \
    -H "Content-Type: application/json" \
    --data @"$PAYLOAD_FILE" \
    -o "$RESP_FILE" \
    -w '%{http_code}' \
    "${API_BASE}/api/director/sessions") || fail "curl POST /api/director/sessions failed"
  CREATE_BODY=$(cat "$RESP_FILE"); rm -f "$RESP_FILE"

  if [[ "$CREATE_STATUS" == "201" ]]; then
    SESSION_ID=$(python3 -c 'import json,sys; print(json.loads(sys.stdin.read())["id"])' <<<"$CREATE_BODY") \
      || fail "could not parse session id from response: $CREATE_BODY"
    note "session: $SESSION_ID (label: $CARD_LABEL, attempt $attempt/$CREATE_RETRIES)"
    break
  fi

  if printf '%s' "$CREATE_BODY" | grep -qE 'bracketed-paste mode not enabled|bracket_paste_flag'; then
    # This IS the condition this card's design deliberately admits as a
    # successful (if unwelcome) ending: the guard added by bdd orcha-55bsht
    # is refusing the codex kickoff outright. Do not retry, do not touch Go
    # source — surface it clearly and let the caller file the follow-up.
    printf 'HTTP %s: %s\n' "$CREATE_STATUS" "$CREATE_BODY" >&2
    tail -30 "$DAEMON_LOG" >&2
    fail "OUTCOME (b): the bracketed-paste guard rejected the plan-mode codex kickoff — see body above. This is a genuine, in-scope finding, not a harness bug. Do not work around it in Go source; file a role:programmer card."
  fi

  if printf '%s' "$CREATE_BODY" | grep -qE 'kickoff turn confirmed in .* collaboration mode after plan-mode entry'; then
    # bdd orcha-woyehf AC3: the rollout PROVED the first turn ran in Default
    # collaboration mode (codexDefaultModeError, HTTP 500) and orcha's one
    # in-process recovery already failed before this error surfaced. That is
    # exactly the condition this harness must fail loudly on; retrying here
    # would retry a proven product failure away. Checked BEFORE the
    # "plan mode not confirmed" retry below so the two can never be confused.
    # The tmux window is already torn down, but the rollout JSONL persists
    # and holds the task_started row that proves the mode.
    printf 'HTTP %s: %s\n' "$CREATE_STATUS" "$CREATE_BODY" >&2
    pa_jsonl_tail "$RESOLVED_PROJECT_DIR" 60 codex >&2 || true
    tail -30 "$DAEMON_LOG" >&2
    fail "proven Default-mode first turn is a hard failure, never retried (bdd orcha-woyehf AC3): the Codex rollout shows the kickoff turn ran in Default collaboration mode and orcha-bnzdvn's recovery did not fix it. Do not retry; file a role:programmer card."
  fi

  if printf '%s' "$CREATE_BODY" | grep -qF 'plan mode not confirmed' && (( attempt < CREATE_RETRIES )); then
    # The ONLY retryable case: a pre-kickoff plan-mode-entry BTab timing
    # flake. No kickoff was delivered and no turn started, so a retry cannot
    # mask a delivery or collaboration-mode failure (see the retry-policy
    # paragraph in the header).
    note "attempt $attempt/$CREATE_RETRIES: transient plan-mode-entry BTab timing flake (unrelated to kickoff delivery) — retrying: $CREATE_BODY"
    continue
  fi

  printf 'HTTP %s: %s\n' "$CREATE_STATUS" "$CREATE_BODY" >&2
  tail -30 "$DAEMON_LOG" >&2
  fail "POST /api/director/sessions returned HTTP $CREATE_STATUS, want 201 (attempt $attempt/$CREATE_RETRIES)"
done
[[ -n "$SESSION_ID" ]] || fail "session id is empty after $CREATE_RETRIES attempts"
printf '\n\n<!-- orcha:%s -->' "$SESSION_ID" >>"$EXPECTED_FILE"

# ---------------------------------------------------------------------------
step "assert exactly one intact rollout JSONL user turn carries the full kickoff"
# ---------------------------------------------------------------------------
# Deliberately reads the persisted codex rollout JSONL, never the tmux pane
# and never GET /api/director/sessions/{id}/messages — see the header
# comment. Discovery keys on session_meta.payload.cwd, which codex records as
# the *symlink-resolved* cwd — RESOLVED_PROJECT_DIR, not $PROJECT_DIR (see
# the AC2 notes on bdd orcha-3oq2rg: passing the unresolved path silently
# finds nothing on macOS, where /tmp -> /private/tmp).
#
# Waits for at least one marked turn to appear AND at least one event_msg
# task_started since baseline (the mode evidence must be given the same
# chance to land as the delivery evidence), then a quiet SETTLE_SECONDS
# window (a split delivery writes its later fragments some time after the
# first one lands), then scores every user turn since baseline. Does NOT
# require the total user-turn count to be 1: codex itself always injects its
# own synthetic <environment_context> user turn ahead of the real kickoff
# (observed live while building this harness), so "total user turns == 1" is
# not a valid signal on codex. Instead this passes only if exactly one turn
# contains BOTH markers, that turn's body is byte-for-byte the full expected
# kickoff (preamble + separator + prompt + session marker) — matching this repo's
# tests/director_long_prompt_delivery_e2e.sh "intact turns" discipline for
# the claude-side long-prompt case — no turn since baseline is a strict
# single-line fragment of the preamble (the reported split-into-many-turns
# symptom), AND the FIRST task_started event since baseline (the kickoff
# turn — a bare-launched codex TUI starts no turn until the kickoff is
# submitted) carries payload.collaboration_mode_kind == "plan" (bdd
# orcha-woyehf). Mode and delivery are scored independently so the diagnosis
# layer below can tell "the first turn ran in Default mode" apart from the
# delivery failure modes.
SCAN_RESULT=$(python3 - "$(pa_codex_sessions_root)" "$RESOLVED_PROJECT_DIR" "$BASELINE_EPOCH" "$PREAMBLE_MARKER" "$INITIAL_MARKER" "$DELIVERY_TIMEOUT" "$SETTLE_SECONDS" "$EXPECTED_FILE" <<'PYEOF'
import glob, json, os, sys, time, datetime

root, cwd, baseline, preamble_marker, initial_marker, timeout, settle, expected_path = (
    sys.argv[1], sys.argv[2], float(sys.argv[3]), sys.argv[4], sys.argv[5],
    float(sys.argv[6]), float(sys.argv[7]), sys.argv[8],
)
with open(expected_path, encoding="utf-8") as f:
    expected_body = f.read().strip()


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
    now = datetime.datetime.now(datetime.timezone.utc)
    matched = []
    for day in (now, now - datetime.timedelta(days=1)):
        d = os.path.join(root, day.strftime("%Y"), day.strftime("%m"), day.strftime("%d"))
        for full in glob.glob(os.path.join(d, "rollout-*.jsonl")):
            try:
                mtime = os.path.getmtime(full)
            except OSError:
                continue
            if mtime + 1.0 < baseline:
                continue
            if not cwd_matches(full):
                continue
            matched.append((mtime, full))
    # Oldest first so multi-file scans read in chronological order.
    matched.sort(key=lambda x: x[0])
    return [m[1] for m in matched]


def parse_ts(ts):
    try:
        return datetime.datetime.fromisoformat(ts.replace("Z", "+00:00")).timestamp()
    except ValueError:
        return None


def scan_once():
    """One pass over every matching rollout file. Returns (turns, tasks):
    turns are user-turn texts since baseline; tasks are
    (epoch, seq, kind, raw_line) for every event_msg task_started since
    baseline, kind being payload.collaboration_mode_kind ("" when missing —
    a missing/unreadable field must FAIL, not pass, per bdd orcha-woyehf
    AC1)."""
    turns = []
    tasks = []
    seq = 0
    for path in discover():
        try:
            with open(path, encoding="utf-8", errors="ignore") as f:
                for raw in f:
                    seq += 1
                    raw = raw.strip()
                    if not raw:
                        continue
                    try:
                        top = json.loads(raw)
                    except ValueError:
                        continue
                    ts = top.get("timestamp")
                    if not ts:
                        continue
                    epoch = parse_ts(ts)
                    if epoch is None or epoch < baseline:
                        continue
                    if top.get("type") == "response_item":
                        item = top.get("payload", {})
                        if item.get("type") != "message" or item.get("role") != "user":
                            continue
                        content = item.get("content", [])
                        text = "\n".join(
                            c.get("text", "") for c in content
                            if isinstance(c, dict) and c.get("type") in ("input_text", "text")
                        )
                        turns.append(text)
                    elif top.get("type") == "event_msg":
                        msg = top.get("payload", {})
                        if msg.get("type") != "task_started":
                            continue
                        kind = msg.get("collaboration_mode_kind")
                        tasks.append((epoch, seq, "" if kind is None else str(kind), raw))
        except OSError:
            continue
    # (epoch, seq) ordering: timestamps first, file order breaking ties, so
    # "first task_started since baseline" is well defined across files.
    tasks.sort(key=lambda t: (t[0], t[1]))
    return turns, tasks


deadline = time.time() + timeout
last_count = 0
stable_since = None
turns = []
tasks = []
while True:
    turns, tasks = scan_once()
    marked = [t for t in turns if preamble_marker in t or initial_marker in t]
    # Break only once BOTH the marked delivery evidence and the mode
    # evidence have had the settle window; if the kickoff turn started but
    # no task_started row ever lands by the deadline, the mode assertion
    # fails on missing evidence rather than passing silently.
    if len(marked) > 0 and len(tasks) > 0:
        if len(marked) != last_count:
            last_count = len(marked)
            stable_since = time.time()
        elif stable_since is not None and time.time() - stable_since >= settle:
            break
    if time.time() >= deadline:
        break
    time.sleep(0.5)

both = [t for t in turns if preamble_marker in t and initial_marker in t]
preamble_only = [t for t in turns if preamble_marker in t and initial_marker not in t]
initial_only = [t for t in turns if initial_marker in t and preamble_marker not in t]
intact = [t for t in both if t.strip() == expected_body]

# Reported symptom: the preamble split into one turn per line. Detect any
# turn since baseline whose stripped body exactly equals one non-empty
# stripped line of the expected preamble portion (the part before the
# "\n\n---\n\n" separator).
preamble_lines = {
    l.strip() for l in expected_body.split("\n\n---\n\n", 1)[0].split("\n") if l.strip()
}
fragment_turns = [t for t in turns if t.strip() in preamble_lines]

delivery_ok = len(both) == 1 and len(intact) == 1 and len(fragment_turns) == 0
first_mode = tasks[0][2] if tasks else ""
first_line = tasks[0][3] if tasks else ""
mode_ok = first_mode == "plan"
result = {
    "ok": delivery_ok and mode_ok,
    "delivery_ok": delivery_ok,
    "mode_ok": mode_ok,
    "total_user_turns_since_baseline": len(turns),
    "both_markers_turns": len(both),
    "preamble_only_turns": len(preamble_only),
    "initial_only_turns": len(initial_only),
    "intact_turns": len(intact),
    "single_line_preamble_fragment_turns": len(fragment_turns),
    "task_started_count": len(tasks),
    "first_task_started_mode": first_mode,
    "first_task_started_line": first_line,
}
print(json.dumps(result))
sys.exit(0 if delivery_ok and mode_ok else 1)
PYEOF
) || SCAN_FAILED=1

note "transcript scan: $SCAN_RESULT"

if [[ "${SCAN_FAILED:-0}" == "1" ]]; then
  TOTAL=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["total_user_turns_since_baseline"])' "$SCAN_RESULT" 2>/dev/null || echo "?")
  BOTH=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["both_markers_turns"])' "$SCAN_RESULT" 2>/dev/null || echo "?")
  PRE_ONLY=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["preamble_only_turns"])' "$SCAN_RESULT" 2>/dev/null || echo "?")
  INIT_ONLY=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["initial_only_turns"])' "$SCAN_RESULT" 2>/dev/null || echo "?")
  INTACT=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["intact_turns"])' "$SCAN_RESULT" 2>/dev/null || echo "?")
  FRAGS=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["single_line_preamble_fragment_turns"])' "$SCAN_RESULT" 2>/dev/null || echo "?")
  TASKS=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["task_started_count"])' "$SCAN_RESULT" 2>/dev/null || echo "?")
  FIRST_MODE=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["first_task_started_mode"])' "$SCAN_RESULT" 2>/dev/null || echo "?")
  FIRST_LINE=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["first_task_started_line"])' "$SCAN_RESULT" 2>/dev/null || echo "?")

  printf '\n--- diagnosis ---\n' >&2
  # Branch priority: "never delivered" first (with zero marked turns and no
  # task_started there is no mode evidence at all), then the orcha-woyehf
  # mode verdict — a first task_started that is not "plan" is the most
  # specific signal this card added, and it must outrank the delivery
  # stories so a recovery re-send (two intact kickoff copies) is never
  # misread as "kickoff split across turns" — then the zero-task_started
  # branch: with delivery evidence present but NO task_started at all, the
  # missing-mode-evidence verdict must still win over every delivery story
  # (review fix, bdd orcha-skd6i3).
  if [[ -z "$SCAN_RESULT" || "$TOTAL" == "?" ]]; then
    printf 'the scan itself produced no parsable result (crash or empty output) — see the scan\n' >&2
    printf 'error above and the raw dumps below; this is a harness failure, not a delivery verdict.\n' >&2
  elif [[ "$BOTH" == "0" && "$PRE_ONLY" == "0" && "$INIT_ONLY" == "0" ]]; then
    if [[ "$TASKS" == "0" ]]; then
      printf 'kickoff never delivered: no rollout JSONL user turn since the baseline mentions either marker,\n' >&2
      printf 'and codex never even started a turn (no task_started event since baseline) — total user turns\n' >&2
      printf 'since baseline, including any codex-injected environment_context turn: %s.\n' "$TOTAL" >&2
    else
      printf 'kickoff never delivered: codex DID start a turn (first task_started collaboration_mode_kind:\n' >&2
      printf '"%s") but no user turn since the baseline mentions either marker — the kickoff text was lost or\n' "$FIRST_MODE" >&2
      printf 'submitted somewhere other than a real user turn. Total user turns since baseline: %s.\n' "$TOTAL" >&2
    fi
  elif [[ "$TASKS" != "0" && "$TASKS" != "?" && "$FIRST_MODE" != "plan" ]]; then
    if [[ -z "$FIRST_MODE" ]]; then
      printf 'collaboration mode could not be proven: the first task_started event since the baseline carries\n' >&2
      printf 'no readable collaboration_mode_kind field. Missing evidence is a FAILURE, not a pass — the\n' >&2
      printf 'assertion cannot distinguish this from the reported Default-mode bug (bdd orcha-woyehf AC1).\n' >&2
      printf 'If the codex CLI changed its rollout event shape, this harness must be updated to match.\n' >&2
    else
      printf 'FIRST TURN RAN IN DEFAULT MODE: the first task_started event since the baseline carries\n' >&2
      printf 'collaboration_mode_kind "%s" (want "plan") — the reported bug: the plan text was delivered as an\n' "$FIRST_MODE" >&2
      printf 'ordinary final answer (no plan banner, no Accept/Reject controls) while orcha still claims\n' >&2
      printf 'planMode:true. The rollout, not orcha’s planMode flag, is the source of truth (bdd orcha-woyehf).\n' >&2
    fi
    if [[ "$BOTH" != "1" || "$INTACT" != "1" ]]; then
      printf 'Delivery is also not exactly one intact kickoff turn (%s both-marker turn(s), %s intact).\n' "$BOTH" "$INTACT" >&2
      printf 'If orcha’s single in-process recovery re-sent the kickoff, the recovery turn explains the extra\n' >&2
      printf 'copies — but the FIRST turn still ran in Default mode, and a later plan-mode turn does not\n' >&2
      printf 'satisfy this assertion.\n' >&2
    fi
    printf 'first task_started line: %s\n' "$FIRST_LINE" >&2
  elif [[ "$TASKS" == "0" ]]; then
    # Review fix (bdd orcha-skd6i3, bdd orcha-woyehf AC1/AC2): with ZERO
    # task_started events since the baseline there is NO mode evidence at
    # all, even when the delivery evidence is intact. The old chain skipped
    # the mode branch (it required TASKS != 0) and fell through to a generic
    # delivery verdict; this must fail with a mode-proof story instead.
    printf 'collaboration mode could not be proven: the rollout has ZERO event_msg task_started events since the\n' >&2
    printf 'baseline, so the kickoff turn never recorded a collaboration_mode_kind. Missing mode evidence is\n' >&2
    printf 'a FAILURE, not a pass (bdd orcha-woyehf AC1) — it cannot be distinguished from the reported\n' >&2
    printf 'Default-mode bug. Either the wait raced the rollout write, discovery matched the wrong rollout\n' >&2
    printf 'file, or the codex CLI changed its rollout event shape (this harness must then be updated).\n' >&2
    if [[ "$BOTH" == "1" && "$INTACT" == "1" ]]; then
      printf 'Delivery itself was intact (exactly one both-marker turn, byte-for-byte) — this is purely a\n' >&2
      printf 'missing-mode-evidence failure, not a delivery failure.\n' >&2
    else
      printf 'Delivery evidence is also incomplete (%s both-marker turn(s), %s intact, %s preamble fragment(s)) —\n' "$BOTH" "$INTACT" "$FRAGS" >&2
      printf 'but the missing mode evidence is the primary failure here.\n' >&2
    fi
  elif [[ "$FRAGS" != "0" && "$FRAGS" != "?" ]]; then
    printf 'kickoff split across multiple turns: %s user turn(s) since baseline are byte-identical to a single\n' "$FRAGS" >&2
    printf 'line of the preamble on its own — exactly the reported bug (tmux converting the pasted\n' >&2
    printf 'preamble+prompt into carriage returns so codex submits it line by line).\n' >&2
  elif [[ "$BOTH" != "1" && "$BOTH" != "0" ]]; then
    printf 'kickoff split across multiple turns: %s separate user turns since baseline carry BOTH markers\n' "$BOTH" >&2
    printf '(want exactly 1) — total user turns since baseline (including any codex-injected\n' >&2
    printf 'environment_context turn): %s.\n' "$TOTAL" >&2
  elif [[ "$INIT_ONLY" == "1" ]]; then
    printf 'only the initial prompt arrived: the single marked user turn has the INITIAL marker but not the\n' >&2
    printf 'Director preamble marker.\n' >&2
  elif [[ "$PRE_ONLY" == "1" ]]; then
    printf 'only the preamble arrived: the single marked user turn has the Director preamble marker but not\n' >&2
    printf 'the INITIAL marker.\n' >&2
  elif [[ "$BOTH" == "1" && "$INTACT" == "0" ]]; then
    printf 'kickoff corrupted: the single marked user turn has BOTH markers, but its body is not byte-for-byte\n' >&2
    printf 'the expected preamble+separator+prompt+session marker — content was dropped, reordered, or altered in transit\n' >&2
    printf 'even though both boundary markers survived.\n' >&2
  else
    printf 'unexpected scan result: %s\n' "$SCAN_RESULT" >&2
  fi

  printf '\n--- pane capture (%s) ---\n%s\n' "${TARGET_SESSION}:director-${SESSION_ID}" "$(pa_capture_pane "$SESSION_ID")" >&2
  pa_jsonl_tail "$RESOLVED_PROJECT_DIR" 60 codex >&2
  tail -30 "$DAEMON_LOG" >&2
  if [[ -z "$SCAN_RESULT" || "$TASKS" == "?" || "$FIRST_MODE" == "?" ]]; then
    fail "the rollout scan did not produce a parsable result — see diagnosis above"
  fi
  if [[ "$TASKS" == "0" ]]; then
    # Review fix (bdd orcha-skd6i3): zero task_started events is a
    # mode-proof failure, not a delivery verdict — give it its own message.
    fail "the kickoff turn's collaboration mode could not be proven: ZERO task_started events since the baseline, so there is no collaboration_mode_kind evidence at all (missing evidence is a failure, not a pass — bdd orcha-woyehf AC1) — see diagnosis above"
  fi
  if [[ "$TASKS" != "0" && "$FIRST_MODE" != "plan" ]]; then
    fail "the kickoff turn did not provably run in Plan collaboration mode (first task_started collaboration_mode_kind: '${FIRST_MODE}', want 'plan') — see diagnosis above"
  fi
  fail "kickoff was not delivered as exactly one intact rollout JSONL user turn matching the full expected preamble+prompt+session marker"
fi

FIRST_MODE=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["first_task_started_mode"])' "$SCAN_RESULT" 2>/dev/null || echo "?")
note "confirmed: the kickoff turn's first task_started carries collaboration_mode_kind '${FIRST_MODE}' (plan), and exactly one rollout JSONL user turn carries the complete kickoff (Director preamble marker, full preamble+separator+prompt+session marker body, INITIAL marker), no split fragments, no other marked turn"

# ---------------------------------------------------------------------------
step "done"
# ---------------------------------------------------------------------------
printf '\nDIRECTOR PLAN-MODE CODEX KICKOFF DELIVERY + COLLABORATION-MODE E2E OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
