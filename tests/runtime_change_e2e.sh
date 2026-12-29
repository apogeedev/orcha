#!/usr/bin/env bash
# Exercise agent overrides through the real dashboard API and bdd store.
# The first worker occupies the only slot so the API/browser fixtures stay
# queued. At the end it loses its window and resumes with a different agent.
# All launches use fake workers in a throwaway /tmp project and tmux server.
#
# Requirements: bdd, tmux, git, curl, python3, node, go (also builds fake
# OpenCode). Install Playwright and Chromium to enable the browser checks.
# ORCHA_BIN can point to a prebuilt binary. KEEP=1 retains the isolated
# instance for debugging. SKIP_RUNTIME_CHANGE_E2E=1 skips the suite.

set -euo pipefail

if [[ "${SKIP_RUNTIME_CHANGE_E2E:-0}" == "1" ]]; then
  echo "SKIP: SKIP_RUNTIME_CHANGE_E2E=1"
  exit 0
fi

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"

KEEP=${KEEP:-0}
PLAYWRIGHT_BIN="${REPO_ROOT}/tools/browser-tests/node_modules/.bin/playwright"

smoke_init runtimechange
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
# Script-local helpers (bdd scoping comes from sbdd in tests/lib/orcha_smoke.sh)
# ---------------------------------------------------------------------------

# do_patch <id> <raw-json-body> — PATCH /api/issue/<id>; sets PATCH_CODE and
# PATCH_BODY. Never uses curl -f: rejection statuses are expectations here.
do_patch() {
  local id=$1 body=$2 tmp="${LOG_DIR}/last_patch_response.json"
  PATCH_CODE=$(curl -sS -m 10 -o "$tmp" -w '%{http_code}' -X PATCH \
    -H 'Content-Type: application/json' -d "$body" \
    "${API_BASE}/api/issue/${id}") || fail "curl PATCH /api/issue/${id} failed"
  PATCH_BODY=$(cat "$tmp")
}

# card_snapshot <id> [strict] — fingerprint of status, priority and labels.
# "strict" keeps every label (rejections must change nothing). Without it the
# agent override is omitted so successful edits must preserve other fields.
card_snapshot() {
  sbdd show "$1" --json | python3 -c '
import json, sys
strict = sys.argv[1] == "strict"
d = json.load(sys.stdin)
labels = sorted(l for l in d.get("labels", [])
                if strict or not l.lower().startswith("agent:"))
print("%s|%s|%s" % (d.get("status", ""), d.get("priority", ""), ",".join(labels)))' "${2:-}"
}

# workspace_snapshot — strict fingerprint of every card, done ones included,
# one "<id>|<status>|<priority>|<labels>" line each.
workspace_snapshot() {
  local ids id snap
  ids=$(sbdd list --all --limit 0 --json | python3 -c '
import json, sys
print("\n".join(sorted(c["id"] for c in json.load(sys.stdin))))') || return 1
  [[ -n "$ids" ]] || return 1
  for id in $ids; do
    snap=$(card_snapshot "$id" strict) || return 1
    printf '%s|%s\n' "$id" "$snap"
  done
}

# expect_unmodified <id> <snapshot-before> <what> [strict]
expect_unmodified() {
  local after
  if ! after=$(card_snapshot "$1" "${4:-}"); then fail "$3: could not re-read card $1"; fi
  [[ "$after" == "$2" ]] \
    || fail "$3: card $1 changed; before [$2] after [$after]"
}

# expect_single_label <id> <lowercase-label> — the card must carry exactly one
# label with that label's "<key>:" prefix and it must be the given one.
expect_single_label() {
  sbdd show "$1" --json | python3 -c '
import json, sys
want = sys.argv[1]
prefix = want.split(":", 1)[0] + ":"
labels = [l.lower() for l in json.load(sys.stdin).get("labels", [])
          if l.lower().startswith(prefix)]
if labels != [want]:
    sys.exit("%s labels %r, want exactly [%r]" % (prefix, labels, want))' "$2" \
    || fail "$1: expected exactly one label of that kind: $2"
}

# expect_no_agent <id> — clearing must remove every agent label.
expect_no_agent() {
  sbdd show "$1" --json | python3 -c '
import json, sys
sys.exit(any(l.lower().startswith("agent:") for l in json.load(sys.stdin).get("labels", [])))' \
    || fail "$1: expected no agent label"
}

# expect_json_error <body> <what>
expect_json_error() {
  printf '%s' "$1" | python3 -c '
import json, sys
try:
    d = json.load(sys.stdin)
except Exception:
    sys.exit("response body is not JSON")
if not (isinstance(d, dict) and d.get("error")):
    sys.exit("no non-empty error field")' \
    || fail "$2: expected a JSON error body, got: $1"
}

# expect_rejected <id> <raw-body> <status> <what> — the PATCH must fail
# with a JSON error body and leave status, priority and ALL labels as they were
# just before the request.
expect_rejected() {
  local id=$1 body=$2 code=$3 what=$4 snap
  snap=$(card_snapshot "$id" strict) || fail "$what: could not read card $id"
  do_patch "$id" "$body"
  [[ "$PATCH_CODE" == "$code" ]] || fail "$what: HTTP $PATCH_CODE, want $code"
  expect_json_error "$PATCH_BODY" "$what"
  expect_unmodified "$id" "$snap" "$what" strict
  note "$what -> HTTP $PATCH_CODE, card untouched"
}

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git curl python3 node go

UI_AVAILABLE=1
if [[ ! -x "$PLAYWRIGHT_BIN" ]]; then
  UI_AVAILABLE=0
  note "playwright not installed — the browser assertions will be skipped;"
  note "  run 'npm ci --ignore-scripts && npx playwright install chromium' in tools/browser-tests to enable them"
else
  note "playwright found: $PLAYWRIGHT_BIN"
fi

smoke_build_orcha

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR"
# ---------------------------------------------------------------------------
smoke_orcha_init
smoke_conventions_rune "Throwaway conventions for the runtime-change e2e test."
smoke_write_fake_claude "${LOG_DIR}/bin" ready

smoke_write_fake_opencode "${LOG_DIR}/opencode"
AGENTS_YAML="$(smoke_fake_agent_yaml "${LOG_DIR}/bin")
$(smoke_fake_opencode_agent_yaml opencode-qa ready)"

smoke_write_config 1 "$AGENTS_YAML" 2s
note "config written: $CONFIG_PATH"

# ---------------------------------------------------------------------------
step "start 'orcha daemon --web-addr 127.0.0.1:0' in detached tmux session"
# ---------------------------------------------------------------------------
smoke_start_daemon

poll_until 15 1 "GET /api/status to return 200" \
  bash -c "curl -fsS -m 3 '${API_BASE}/api/status' >/dev/null"
note "API is up"

# ---------------------------------------------------------------------------
step "saturate the dispatch slot with a sacrificial card"
# ---------------------------------------------------------------------------
SACRIFICE_ID=$(sbdd_create "Print a hello banner" \
  "Occupies the single dispatch slot so the runtime-change fixture cards below stay parked." \
  2 role:programmer agent:claude)
[[ -n "$SACRIFICE_ID" ]] || fail "could not create the sacrificial card"
note "sacrificial card: $SACRIFICE_ID"

smoke_wait_window "$SACRIFICE_ID" 60
poll_until 20 1 "sacrificial card $SACRIFICE_ID to be in_progress" \
  sbdd_status_is "$SACRIFICE_ID" in_progress
note "dispatch slot saturated; fixture cards will stay parked"

# ---------------------------------------------------------------------------
step "seed fixture cards"
# ---------------------------------------------------------------------------
CARD_OK_TITLE="Agent override target ${TS}"
CARD_OK=$(sbdd_create "$CARD_OK_TITLE" \
  "Seeded by tests/runtime_change_e2e.sh for the PATCH success path." \
  2 role:qa)
[[ -n "$CARD_OK" ]] || fail "could not create the target card"

CARD_CLOSED_TITLE="Closed agent override fixture ${TS}"
CARD_CLOSED=$(sbdd_create "$CARD_CLOSED_TITLE" \
  "Seeded by tests/runtime_change_e2e.sh for the done-category rejection." \
  2 role:qa)
[[ -n "$CARD_CLOSED" ]] || fail "could not create the closed card"
sbdd update "$CARD_CLOSED" --status closed >/dev/null \
  || fail "could not close $CARD_CLOSED"
[[ "$(sbdd_status "$CARD_CLOSED")" == "closed" ]] \
  || fail "$CARD_CLOSED did not end up closed"

CARD_REVIEW_TITLE="Review agent override fixture ${TS}"
CARD_REVIEW=$(sbdd_create "$CARD_REVIEW_TITLE" \
  "Seeded by tests/runtime_change_e2e.sh for editing an override on a review card." \
  2 role:qa "review-of:$CARD_OK" agent:claude)
[[ -n "$CARD_REVIEW" ]] || fail "could not create the review fixture card"

SNAP_OK=$(card_snapshot "$CARD_OK")
note "target=$CARD_OK closed=$CARD_CLOSED review=$CARD_REVIEW"

# ---------------------------------------------------------------------------
step "GET /api/runtimes lists every configured agent, including opencode-qa"
# ---------------------------------------------------------------------------
RUNTIMES_RESP=$(curl -fsS -m 10 "${API_BASE}/api/runtimes") \
  || fail "curl GET /api/runtimes failed"

python3 - "$RUNTIMES_RESP" <<'PYEOF' \
  || { printf '%s\n' "$RUNTIMES_RESP" >&2; fail "GET /api/runtimes payload wrong"; }
import json, sys
arr = json.loads(sys.argv[1])
if not isinstance(arr, list) or not arr:
    sys.exit("expected a non-empty JSON array")
names = [a.get("name") for a in arr]
if any(not n for n in names):
    sys.exit("every entry must carry the agent name, got %r" % names)
missing = [n for n in ["claude", "codex", "claude-director", "codex-director",
                       "opencode-qa"] if n not in names]
if missing:
    sys.exit("missing agents %r in %r" % (missing, names))
oc = next(a for a in arr if a.get("name") == "opencode-qa")
if oc.get("runtime") != "opencode":
    sys.exit("opencode-qa family = %r, want 'opencode'" % oc.get("runtime"))
print("  · /api/runtimes: %d agents incl. opencode-qa (family opencode)" % len(arr))
PYEOF

# ---------------------------------------------------------------------------
step "PATCH sets, preserves, and clears an agent override"
# ---------------------------------------------------------------------------
do_patch "$CARD_OK" '{"agent":"opencode-qa"}'
[[ "$PATCH_CODE" == "200" ]] \
  || { printf '%s\n' "$PATCH_BODY" >&2; fail "PATCH agent=opencode-qa on $CARD_OK: HTTP $PATCH_CODE, want 200"; }

python3 - "$PATCH_BODY" <<'PYEOF' \
  || { printf '%s\n' "$PATCH_BODY" >&2; fail "PATCH response body wrong for $CARD_OK"; }
import json, sys
d = json.loads(sys.argv[1])
if d.get("agentOverride") != "opencode-qa":
    sys.exit("agentOverride = %r, want 'opencode-qa'" % d.get("agentOverride"))
if d.get("status") != "open":
    sys.exit("status = %r, want 'open'" % d.get("status"))
if d.get("role") != "qa" or d.get("runtime"):
    sys.exit("expected role qa and no launch family on the queued card")
PYEOF

expect_single_label "$CARD_OK" agent:opencode-qa
expect_unmodified "$CARD_OK" "$SNAP_OK" "set override"

do_patch "$CARD_OK" '{"agent":"opencode-qa"}'
[[ "$PATCH_CODE" == "200" ]] \
  || fail "idempotent PATCH on $CARD_OK: HTTP $PATCH_CODE, want 200"
expect_single_label "$CARD_OK" agent:opencode-qa
expect_unmodified "$CARD_OK" "$SNAP_OK" "idempotent PATCH"

do_patch "$CARD_OK" '{"agent":""}'
[[ "$PATCH_CODE" == "200" ]] \
  || fail "clear override on $CARD_OK: HTTP $PATCH_CODE, want 200"
expect_no_agent "$CARD_OK"
expect_unmodified "$CARD_OK" "$SNAP_OK" "clear override"

# ---------------------------------------------------------------------------
step "PATCH rejection cases leave the card unmodified"
# ---------------------------------------------------------------------------
expect_rejected "$CARD_OK" '{"agent":"no-such-agent"}' 400 "unknown agent name"
expect_rejected "$CARD_OK" '{}' 400 "missing agent field"
expect_rejected "$CARD_OK" 'this is not json' 400 "malformed JSON body"
expect_rejected "$CARD_CLOSED" '{"agent":"codex"}' 409 "done-category card"

# An unknown target has no card of its own to compare, so prove that no card
# appeared, vanished or changed anywhere in the isolated workspace.
SNAP_ALL=$(workspace_snapshot) || fail "unknown card: could not read the workspace"
do_patch "orcha-doesnotexist" '{"agent":"codex"}'
[[ "$PATCH_CODE" == "404" ]] \
  || fail "unknown card: HTTP $PATCH_CODE, want 404"
expect_json_error "$PATCH_BODY" "unknown card"
SNAP_ALL_AFTER=$(workspace_snapshot) || fail "unknown card: could not re-read the workspace"
[[ "$SNAP_ALL_AFTER" == "$SNAP_ALL" ]] \
  || fail "unknown card: workspace changed; before [$SNAP_ALL] after [$SNAP_ALL_AFTER]"
note "unknown card -> HTTP $PATCH_CODE, every card untouched"

# ---------------------------------------------------------------------------
step "browser: set and clear an override, edit a review card, and check mobile and closed controls"
# ---------------------------------------------------------------------------
if [[ "$UI_AVAILABLE" == 1 ]]; then
  SNAP_REVIEW=$(card_snapshot "$CARD_REVIEW")
  export ORCHA_WEB_URL="$API_BASE"
  export TEST_AGENT_CARD_ID="$CARD_OK"
  export TEST_REVIEW_CARD_ID="$CARD_REVIEW"
  export TEST_CLOSED_CARD_ID="$CARD_CLOSED"
  export TEST_CLOSED_CARD_TITLE="$CARD_CLOSED_TITLE"

  (cd "${REPO_ROOT}/tools/browser-tests" && \
    node "$PLAYWRIGHT_BIN" test tests/issue-modal-runtime.spec.js) \
    || { tail -30 "$DAEMON_LOG" >&2; fail "Playwright issue-modal-runtime spec failed"; }

  expect_no_agent "$CARD_OK"
  expect_unmodified "$CARD_OK" "$SNAP_OK" "UI cleared override"
  expect_single_label "$CARD_REVIEW" agent:opencode-qa
  expect_unmodified "$CARD_REVIEW" "$SNAP_REVIEW" "UI changed review override"
else
  note "SKIP browser assertions: playwright not installed"
fi

# ---------------------------------------------------------------------------
step "a running card switches agents on resume and keeps its override"
# ---------------------------------------------------------------------------
WORKTREE=$(sbdd_field "$SACRIFICE_ID" worktree)
[[ -d "$WORKTREE" ]] || fail "missing worker worktree for $SACRIFICE_ID"
wait_for 30 500 "the first Claude kickoff" test -s "$(smoke_kickoff_file "$WORKTREE")"
expect_single_label "$SACRIFICE_ID" runtime:claude
expect_single_label "$SACRIFICE_ID" launched-agent:claude
ORIGINAL_WINDOW=$(tmux display-message -p -t "$TARGET_SESSION:=$(smoke_window_for "$SACRIFICE_ID")" '#{window_id}')
[[ -n "$ORIGINAL_WINDOW" ]] || fail "could not resolve the original worker window"

SNAP_RUNNING=$(card_snapshot "$SACRIFICE_ID")
do_patch "$SACRIFICE_ID" '{"agent":"opencode-qa"}'
[[ "$PATCH_CODE" == "200" ]] || fail "change running card agent: HTTP $PATCH_CODE, want 200"
expect_single_label "$SACRIFICE_ID" agent:opencode-qa
expect_unmodified "$SACRIFICE_ID" "$SNAP_RUNNING" "override while Claude is running"

# Leave recoverable work so the daemon resumes the same card and worktree.
printf 'Work in progress\n' >"$WORKTREE/resume-probe.txt"
tmux kill-window -t "$ORIGINAL_WINDOW"
smoke_wait_log "msg=resume.started.*card=${SACRIFICE_ID}" "daemon to resume $SACRIFICE_ID" 60
smoke_wait_window "$SACRIFICE_ID" 30
smoke_assert_worker_cwd "$SACRIFICE_ID" "$WORKTREE"
wait_for 45 500 "the resumed OpenCode prompt" test -s "$(smoke_opencode_state_file "$WORKTREE" prompts.jsonl)"
sbdd_status_is "$SACRIFICE_ID" in_progress || fail "resumed card is no longer in progress"
expect_single_label "$SACRIFICE_ID" launched-agent:opencode-qa
expect_single_label "$SACRIFICE_ID" runtime:opencode
expect_single_label "$SACRIFICE_ID" agent:opencode-qa
smoke_assert_opencode_contract

printf '\nAGENT OVERRIDE E2E OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
