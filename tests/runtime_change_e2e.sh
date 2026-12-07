#!/usr/bin/env bash
# Change-runtime e2e test (bdd orcha-tmpbgu, covering the runtime control
# added by orcha-yx5zam: GET /api/runtimes, PATCH /api/issue/{id} with
# {"runtime":"<agent-name>"}, and the card-modal runtime control + dialog in
# the dashboard).
#
# The Go unit tests on the two parent cards cover handler semantics against
# fakes; what they cannot see is the wiring: a real orcha process serving the
# real embedded dashboard with a real bdd store behind it. This script drives
# exactly that, against an isolated instance created under /tmp with its own
# bdd workspace and its own tmux session — never the live daemon, never the
# real repo workspace. It tears the instance down on success and on failure.
#
# What it exercises:
#   - GET /api/runtimes returns every configured agent (builtins plus an
#     OpenCode-family agent), each entry carrying the agent name
#   - PATCH success path: 200 + refreshed detail, and `bdd show` then reports
#     EXACTLY ONE runtime: label with the new agent name — persistence in the
#     store, not just an optimistic response body
#   - each change leaves exactly one override:<agent> label, replacing the
#     previous one
#   - a successful PATCH leaves model:/effort:/role: labels, status and
#     priority untouched (the daemon rewrites model:/effort: at the next
#     spawn; the API must not touch them)
#   - every rejection case (unknown agent; missing/empty runtime; malformed
#     body; unknown card; done-category card; review-of: card) returns
#     non-2xx with a JSON error body and leaves status, priority and all
#     labels unmodified
#   - the card modal renders the runtime control on a non-closed card (both
#     the desktop and the mobile IssueModal call sites) and not on a closed
#     one, via tools/browser-tests/tests/issue-modal-runtime.spec.js; the
#     spec also saves two runtime changes through the dialog, checking the
#     Status card's override tag, and this script verifies each landed in bdd
#
# Dispatch is saturated first with one sacrificial card handed to the fake
# claude runtime (see tests/lib/orcha_smoke.sh), so the fixture cards stay
# parked in open and nothing else mutates their labels mid-test. The fixture
# cards are pre-labeled role:/runtime: so even if that protection ever broke,
# the daemon would only ever hand them the harmless fake binary, never a real
# agent and never the unreachable LLM classifier.
#
# Requirements: bdd, tmux, git, curl, python3, node, go (unless ORCHA_BIN is
# set). The browser assertions additionally need Playwright installed in
# tools/browser-tests (npm ci --ignore-scripts, then 'playwright install
# chromium'); when it is missing the API part still runs and the browser part
# is skipped with a note.
#
# Environment overrides:
#   ORCHA_BIN              path to a pre-built orcha binary
#   KEEP                   set to 1 to skip teardown (debugging)
#   SKIP_RUNTIME_CHANGE_E2E set to 1 to skip this test entirely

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
# labels a successful runtime PATCH owns are left out, so it asserts that
# everything else (role:/model:/effort: included) stayed put.
card_snapshot() {
  sbdd show "$1" --json | python3 -c '
import json, sys
strict = sys.argv[1] == "strict"
owned = ("runtime:", "runtime-edit:", "override:", "launched-agent:",
         "launched-fallback-for:")
d = json.load(sys.stdin)
labels = sorted(l for l in d.get("labels", [])
                if strict or not (l.lower() == "runtime-override"
                                  or l.lower().startswith(owned)))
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

# expect_agent_labels <id> <agent> — after a runtime change: exactly one
# runtime: and exactly one override: label, both naming the agent.
expect_agent_labels() {
  expect_single_label "$1" "runtime:$2"
  expect_single_label "$1" "override:$2"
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

# expect_rejected <id> <raw-body> <what> — the PATCH must come back non-2xx
# with a JSON error body and leave status, priority and ALL labels as they were
# just before the request.
expect_rejected() {
  local id=$1 body=$2 what=$3 snap
  snap=$(card_snapshot "$id" strict) || fail "$what: could not read card $id"
  do_patch "$id" "$body"
  if [[ "$PATCH_CODE" =~ ^2 ]]; then
    fail "$what: expected a non-2xx status, got $PATCH_CODE"
  fi
  expect_json_error "$PATCH_BODY" "$what"
  expect_unmodified "$id" "$snap" "$what" strict
  note "$what -> HTTP $PATCH_CODE, card untouched"
}

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git curl python3 node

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

# One fake claude agent (for the sacrificial dispatch below) plus an
# OpenCode-family agent that exists only in the registry: GET /api/runtimes
# must advertise it and PATCH must accept it, but nothing ever spawns it.
AGENTS_YAML="$(smoke_fake_agent_yaml "${LOG_DIR}/bin")
  - name: opencode-qa
    model: openrouter/z-ai/glm-5.3-flash
    effort: high
    permission_mode: yolo
    reviewer: claude"

# max-active 1, saturated below: the fixture cards must stay parked in open,
# because a claim would rewrite their model:/effort: labels behind the test's
# back and the unchanged-labels assertions would race dispatch, not the PATCH.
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
  2 role:programmer runtime:claude)
[[ -n "$SACRIFICE_ID" ]] || fail "could not create the sacrificial card"
note "sacrificial card: $SACRIFICE_ID"

smoke_wait_window "$SACRIFICE_ID" 60
poll_until 20 1 "sacrificial card $SACRIFICE_ID to be in_progress" \
  sbdd_status_is "$SACRIFICE_ID" in_progress
note "dispatch slot saturated; fixture cards will stay parked"

# ---------------------------------------------------------------------------
step "seed fixture cards"
# ---------------------------------------------------------------------------
CARD_OK_TITLE="Runtime change target ${TS}"
CARD_OK=$(sbdd_create "$CARD_OK_TITLE" \
  "Seeded by tests/runtime_change_e2e.sh for the PATCH success path." \
  2 role:qa runtime:claude model:opus effort:high)
[[ -n "$CARD_OK" ]] || fail "could not create the target card"

CARD_CLOSED_TITLE="Runtime change closed card ${TS}"
CARD_CLOSED=$(sbdd_create "$CARD_CLOSED_TITLE" \
  "Seeded by tests/runtime_change_e2e.sh for the done-category rejection." \
  2 role:qa runtime:claude model:opus effort:high)
[[ -n "$CARD_CLOSED" ]] || fail "could not create the closed card"
sbdd update "$CARD_CLOSED" --status closed >/dev/null \
  || fail "could not close $CARD_CLOSED"
[[ "$(sbdd_status "$CARD_CLOSED")" == "closed" ]] \
  || fail "$CARD_CLOSED did not end up closed"

CARD_REVIEW_TITLE="Runtime change review card ${TS}"
CARD_REVIEW=$(sbdd_create "$CARD_REVIEW_TITLE" \
  "Seeded by tests/runtime_change_e2e.sh for the review-card rejection." \
  2 role:qa runtime:claude model:opus effort:high "review-of:$CARD_OK")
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
note "acceptance #2 OK"

# ---------------------------------------------------------------------------
step "PATCH success path: runtime label swaps and everything else stays put"
# ---------------------------------------------------------------------------
do_patch "$CARD_OK" '{"runtime":"opencode-qa"}'
[[ "$PATCH_CODE" == "200" ]] \
  || { printf '%s\n' "$PATCH_BODY" >&2; fail "PATCH runtime=opencode-qa on $CARD_OK: HTTP $PATCH_CODE, want 200"; }

python3 - "$PATCH_BODY" <<'PYEOF' \
  || { printf '%s\n' "$PATCH_BODY" >&2; fail "PATCH response body wrong for $CARD_OK"; }
import json, sys
d = json.loads(sys.argv[1])
if d.get("runtimeAgent") != "opencode-qa":
    sys.exit("runtimeAgent = %r, want 'opencode-qa'" % d.get("runtimeAgent"))
if d.get("status") != "open":
    sys.exit("status = %r, want 'open'" % d.get("status"))
if d.get("model") != "opus" or d.get("effort") != "high" or d.get("role") != "qa":
    sys.exit("model/effort/role = %r/%r/%r, want opus/high/qa"
             % (d.get("model"), d.get("effort"), d.get("role")))
print("  · PATCH response: runtimeAgent=opencode-qa, model/effort/role intact")
PYEOF

expect_agent_labels "$CARD_OK" opencode-qa
expect_unmodified "$CARD_OK" "$SNAP_OK" "success PATCH"
note "bdd shows exactly one runtime: and override: label (opencode-qa) and unchanged status/priority/model:/effort:/role: labels"

# Same-value PATCH again: must stay accepted and leave exactly one label (the
# bdd add-before-remove ordering trap in normalizeRuntimeLabels).
do_patch "$CARD_OK" '{"runtime":"opencode-qa"}'
[[ "$PATCH_CODE" == "200" ]] \
  || fail "idempotent PATCH on $CARD_OK: HTTP $PATCH_CODE, want 200"
expect_agent_labels "$CARD_OK" opencode-qa
expect_unmodified "$CARD_OK" "$SNAP_OK" "idempotent PATCH"
note "idempotent PATCH OK — still exactly one runtime: and override: label"

# Restore the pre-selected agent the browser spec below expects on the pill.
do_patch "$CARD_OK" '{"runtime":"claude"}'
[[ "$PATCH_CODE" == "200" ]] \
  || fail "PATCH runtime=claude on $CARD_OK: HTTP $PATCH_CODE, want 200"
expect_agent_labels "$CARD_OK" claude
expect_unmodified "$CARD_OK" "$SNAP_OK" "restore PATCH"
note "acceptance #3 and #4 OK"

# ---------------------------------------------------------------------------
step "PATCH rejection cases leave the card unmodified"
# ---------------------------------------------------------------------------
expect_rejected "$CARD_OK" '{"runtime":"no-such-agent"}' \
  "unknown agent name"
expect_rejected "$CARD_OK" '{"runtime":""}' \
  "empty runtime field"
expect_rejected "$CARD_OK" '{}' \
  "missing runtime field"
expect_rejected "$CARD_OK" 'this is not json' \
  "malformed JSON body"
expect_rejected "$CARD_CLOSED" '{"runtime":"codex"}' \
  "done-category card"
expect_rejected "$CARD_REVIEW" '{"runtime":"codex"}' \
  "review-of: card"

# An unknown target has no card of its own to compare, so prove that no card
# appeared, vanished or changed anywhere in the isolated workspace.
SNAP_ALL=$(workspace_snapshot) || fail "unknown card: could not read the workspace"
do_patch "orcha-doesnotexist" '{"runtime":"codex"}'
[[ "$PATCH_CODE" == "404" ]] \
  || fail "unknown card: HTTP $PATCH_CODE, want 404"
expect_json_error "$PATCH_BODY" "unknown card"
SNAP_ALL_AFTER=$(workspace_snapshot) || fail "unknown card: could not re-read the workspace"
[[ "$SNAP_ALL_AFTER" == "$SNAP_ALL" ]] \
  || fail "unknown card: workspace changed; before [$SNAP_ALL] after [$SNAP_ALL_AFTER]"
note "unknown card -> HTTP $PATCH_CODE, every card untouched"
note "acceptance #5 OK"

# ---------------------------------------------------------------------------
step "browser: the card modal runtime control on desktop, mobile, and closed cards"
# ---------------------------------------------------------------------------
if [[ "$UI_AVAILABLE" == 1 ]]; then
  export ORCHA_WEB_URL="$API_BASE"
  export TEST_RUNTIME_CARD_ID="$CARD_OK"
  export TEST_RUNTIME_CARD_TITLE="$CARD_OK_TITLE"
  export TEST_CLOSED_CARD_ID="$CARD_CLOSED"
  export TEST_CLOSED_CARD_TITLE="$CARD_CLOSED_TITLE"
  export TEST_UI_CURRENT_AGENT="claude"
  export TEST_UI_TARGET_AGENT="codex"

  # run_spec [playwright args...]
  run_spec() {
    (cd "${REPO_ROOT}/tools/browser-tests" && \
      node "$PLAYWRIGHT_BIN" test tests/issue-modal-runtime.spec.js "$@") \
      || { tail -30 "$DAEMON_LOG" >&2; fail "Playwright issue-modal-runtime spec failed"; }
  }

  # The spec saves through the real dialog -> PATCH -> store path; prove each
  # change reached bdd, not just the dashboard state.
  run_spec
  expect_agent_labels "$CARD_OK" codex
  expect_unmodified "$CARD_OK" "$SNAP_OK" "UI runtime change"
  note "UI runtime change persisted in bdd"

  # Second change: the new override tag must replace the first one.
  export TEST_UI_CURRENT_AGENT="codex"
  export TEST_UI_TARGET_AGENT="opencode-qa"
  run_spec --grep "save changes the runtime"
  expect_agent_labels "$CARD_OK" opencode-qa
  expect_unmodified "$CARD_OK" "$SNAP_OK" "second UI runtime change"
  note "second UI runtime change replaced the override: label"
else
  note "SKIP browser assertions: playwright not installed"
fi
note "acceptance #6 OK (or skipped with playwright absent)"

# ---------------------------------------------------------------------------
# Done
# ---------------------------------------------------------------------------
printf '\nRUNTIME CHANGE E2E OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
[[ "$UI_AVAILABLE" == 1 ]] || printf 'NOTE: browser assertions were skipped (playwright not installed).\n'
