#!/usr/bin/env bash
# Card image attachment + lightbox e2e test (bdd orcha-244nc3, covering the
# display feature added by orcha-4lygdp: image thumbnails above the
# description, a click-to-zoom lightbox, and download chips for non-image
# attachments in the dashboard's card modal).
#
# Runs against an isolated instance created under /tmp with its own bdd
# workspace and its own tmux session — never the live daemon, never the real
# repo workspace.
#
# The fixture cards carry pre-set role:/runtime: labels so the daemon's LLM
# classifier is never consulted (dispatch.Dispatcher.resolveRoleRuntime skips
# straight to agentForRuntime when both labels are already present). This
# matters even with dispatch.max-active: 0 in config: Dispatcher.New defaults
# any MaxActive <= 0 to DefaultMaxActive (1), so a card left without role:/
# runtime: labels IS still picked up for dispatch and, in this hermetic setup
# with no reachable LLM and no role runes, fails classification 3 times and
# gets auto-escalated with the `human` label — which then makes bdd's
# readiness predicate exclude it, so it silently vanishes from every
# dashboard column mid-test. Pre-labeling plus a fake claude binary (see
# smoke_write_fake_claude) sidesteps that raceable-looking-but-not-actually-
# fixable-by-speed failure mode entirely: dispatch still runs, but against a
# harmless stub that never leaves the fixture card's window.
#
# What it exercises, driven by
# tools/browser-tests/tests/issue-modal-attachments.spec.js:
#   - open a card with two distinct image attachments and one non-image
#     attachment; assert thumbnails + chip render, and Attachments precedes
#     Description in DOM order
#   - click the SECOND thumbnail; assert the lightbox resolves to that
#     attachment's uuid, not the first
#   - press Escape once: lightbox closes, card modal stays open
#   - press Escape again: card modal closes
#   - reopen the lightbox and close it via its "X" control instead of Escape
#   - open a card with no attachments; assert no "Attachments" heading renders
#
# Requirements: bdd, tmux, git, curl, python3, node, go (unless ORCHA_BIN is
# set), Playwright installed in tools/browser-tests (npm install). Missing
# Playwright skips the test cleanly.
#
# Environment overrides:
#   ORCHA_BIN                        path to a pre-built orcha binary
#   KEEP                             set to 1 to skip teardown (debugging)
#   SKIP_ISSUE_MODAL_ATTACHMENTS_E2E set to 1 to skip this test entirely

set -euo pipefail

if [[ "${SKIP_ISSUE_MODAL_ATTACHMENTS_E2E:-0}" == "1" ]]; then
  echo "SKIP: SKIP_ISSUE_MODAL_ATTACHMENTS_E2E=1"
  exit 0
fi

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"

KEEP=${KEEP:-0}
PLAYWRIGHT_BIN="${REPO_ROOT}/tools/browser-tests/node_modules/.bin/playwright"
FIXTURES_DIR="${REPO_ROOT}/tools/browser-tests/fixtures"

smoke_init imgattach
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git curl python3 node

if [[ ! -x "$PLAYWRIGHT_BIN" ]]; then
  skip "Playwright not installed — run 'npm install' in tools/browser-tests to enable this test"
fi
note "playwright found: $PLAYWRIGHT_BIN"

for f in attachment-image-a.png attachment-image-b.png attachment-note.txt; do
  [[ -f "${FIXTURES_DIR}/${f}" ]] || fail "missing fixture: ${FIXTURES_DIR}/${f}"
done
note "fixtures present"

smoke_build_orcha

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR"
# ---------------------------------------------------------------------------
smoke_orcha_init
smoke_conventions_rune "Throwaway conventions for the issue-modal attachments e2e test."
smoke_write_fake_claude "${LOG_DIR}/bin" ready

# max-active 1 with a fake claude agent (see the note above): the fixture
# cards below always carry role:/runtime: labels, so if the daemon dispatches
# them it only ever hands them to the harmless fake binary, never a real
# agent.
smoke_write_config 1 "$(smoke_fake_agent_yaml "${LOG_DIR}/bin")"

# ---------------------------------------------------------------------------
step "start 'orcha daemon --web-addr 127.0.0.1:0' in detached tmux session"
# ---------------------------------------------------------------------------
smoke_start_daemon

poll_until 15 1 "GET /api/status to return 200" \
  bash -c "curl -fsS -m 3 '${API_BASE}/api/status' >/dev/null"
note "API is up"

# ---------------------------------------------------------------------------
step "seed a card with two distinct image attachments and one non-image attachment"
# ---------------------------------------------------------------------------
CARD_TITLE="Attachment display test card ${TS}"
CARD_ID=$(sbdd_create "$CARD_TITLE" \
  "Seeded by tests/issue_modal_attachments_e2e.sh to exercise card modal image attachments and the lightbox." \
  2 role:qa runtime:claude)
[[ -n "$CARD_ID" ]] || fail "could not create the fixture card"
note "fixture card: $CARD_ID"

sbdd attachment add "$CARD_ID" "${FIXTURES_DIR}/attachment-image-a.png" --silent >/dev/null \
  || fail "failed to add attachment-image-a.png to $CARD_ID"
sbdd attachment add "$CARD_ID" "${FIXTURES_DIR}/attachment-image-b.png" --silent >/dev/null \
  || fail "failed to add attachment-image-b.png to $CARD_ID"
sbdd attachment add "$CARD_ID" "${FIXTURES_DIR}/attachment-note.txt" --silent >/dev/null \
  || fail "failed to add attachment-note.txt to $CARD_ID"

ATTACH_COUNT=$(sbdd show "$CARD_ID" --json \
  | python3 -c 'import json,sys; print(len(json.load(sys.stdin).get("attachments", [])))')
[[ "$ATTACH_COUNT" == "3" ]] || fail "expected 3 attachments on $CARD_ID, got $ATTACH_COUNT"
note "seeded $CARD_ID with 3 attachments (2 images, 1 non-image)"

# ---------------------------------------------------------------------------
step "seed a card with no attachments"
# ---------------------------------------------------------------------------
EMPTY_CARD_TITLE="Attachment display test card (no attachments) ${TS}"
EMPTY_CARD_ID=$(sbdd_create "$EMPTY_CARD_TITLE" \
  "Seeded by tests/issue_modal_attachments_e2e.sh to guard against an empty Attachments section rendering." \
  2 role:qa runtime:claude)
[[ -n "$EMPTY_CARD_ID" ]] || fail "could not create the empty-attachments card"
note "empty-attachments card: $EMPTY_CARD_ID"

# ---------------------------------------------------------------------------
step "run Playwright issue-modal-attachments spec"
# ---------------------------------------------------------------------------
export ORCHA_WEB_URL="$API_BASE"
export TEST_CARD_ID="$CARD_ID"
export TEST_CARD_TITLE="$CARD_TITLE"
export TEST_EMPTY_CARD_ID="$EMPTY_CARD_ID"
export TEST_EMPTY_CARD_TITLE="$EMPTY_CARD_TITLE"

(cd "${REPO_ROOT}/tools/browser-tests" && \
  node "$PLAYWRIGHT_BIN" test tests/issue-modal-attachments.spec.js) \
  || { tail -30 "$DAEMON_LOG" >&2; fail "Playwright issue-modal-attachments spec failed"; }

note "Playwright spec passed"

# ---------------------------------------------------------------------------
# Done
# ---------------------------------------------------------------------------
printf '\nISSUE MODAL ATTACHMENTS E2E OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
