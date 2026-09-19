#!/usr/bin/env bash
# Director composer attachment e2e test (bd orcha-adaqkq; extended by bd
# orcha-3nfzg6 for orcha-kgxjde / orcha-mbq3kk).
#
# Replaces tests/director_image_attach_e2e.sh, which drove the in-session
# composer's attach affordance before orcha-wg2yy7 moved image attachments to
# the "New session" landing composer (PromptBox / DirectorLanding) and added
# clipboard paste. orcha-kgxjde/orcha-mbq3kk later widened attachments beyond
# images to any UTF-8 plain-text file, preserved real filenames end to end,
# and gave the in-session composer (DirectorSessionView) its own attach
# affordance again. The landing composer needs no pre-existing director
# session, so unlike the old harness this one does not create a seed session
# — the Playwright spec drives session creation itself through the UI, then
# reuses that open session to exercise the in-session composer.
#
# What it exercises, against an isolated /tmp instance with its own bdd
# workspace and its own tmux session (never the live daemon):
#   1. Boot a throwaway orcha daemon with a claude-director agent config.
#   2. Run the Playwright spec
#      (tools/browser-tests/tests/director-new-session-attach.spec.js), which
#      drives the browser:
#        — choose an image via the attach button → composer chip labelled
#          with the real filename (never the literal "<image>")
#        — drop an image onto the landing composer → composer chip appears
#        — paste an image → composer chip appears; paste plain text → no chip
#        — remove a chip before send → chip clears, send re-disables
#        — attach a genuinely unsupported binary (a PDF) → no chip settles
#        — send text + a markdown attachment → session opens, transcript
#          shows a chip labelled with the real filename, and the rendered
#          transcript never leaks the server-side upload directory path for
#          either an image or a text extension
#        — attach and send a file from the in-session composer of an
#          already-open session → message and its chip appear in the
#          transcript
#   3. Tear down: kill daemon, director-* tmux windows, remove temp state.
#
# Requirements: bdd, tmux, git, curl, python3, node, go (unless ORCHA_BIN is
# set), Playwright installed in tools/browser-tests (npm install), and the
# claude CLI. Missing Playwright or claude skips the test cleanly.
#
# Environment overrides:
#   ORCHA_BIN               path to a pre-built orcha binary
#   LLAMA_URL               LLM base-url (default: http://127.0.0.1:8083)
#   CLASSIFIER_MODEL        llm.model for the classifier (default: gemma-4-e4b)
#   KEEP                    set to 1 to skip teardown (useful for debugging)
#   SKIP_NEW_SESSION_ATTACH_E2E  set to 1 to skip this test entirely

set -euo pipefail

if [[ "${SKIP_NEW_SESSION_ATTACH_E2E:-0}" == "1" ]]; then
  echo "SKIP: SKIP_NEW_SESSION_ATTACH_E2E=1"
  exit 0
fi

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"

LLAMA_URL=${LLAMA_URL:-http://127.0.0.1:8083}
CLASSIFIER_MODEL=${CLASSIFIER_MODEL:-gemma-4-e4b}
KEEP=${KEEP:-0}
PLAYWRIGHT_BIN="${REPO_ROOT}/tools/browser-tests/node_modules/.bin/playwright"

smoke_init newattach

smoke_cleanup_extra() {
  if tmux has-session -t "$TARGET_SESSION" 2>/dev/null; then
    tmux list-windows -t "$TARGET_SESSION" -F '#{window_name}' 2>/dev/null \
      | grep -E '^director-' \
      | while read -r win; do
          tmux kill-window -t "${TARGET_SESSION}:${win}" 2>/dev/null || true
        done || true
  fi
}
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git curl python3 node

if ! command -v claude >/dev/null 2>&1; then
  skip "claude CLI not found on PATH — install claude to run this test"
fi
note "claude found: $(command -v claude)"

if [[ ! -x "$PLAYWRIGHT_BIN" ]]; then
  skip "Playwright not installed — run 'npm install' in tools/browser-tests to enable this test"
fi
note "playwright found: $PLAYWRIGHT_BIN"

smoke_build_orcha

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR"
# ---------------------------------------------------------------------------
smoke_orcha_init
smoke_conventions_rune "Throwaway conventions for the new session attach e2e test."

# max-active 0: this daemon only runs director sessions, never dispatch work.
smoke_write_config 0

# ---------------------------------------------------------------------------
step "start 'orcha daemon --web-addr 127.0.0.1:0' in detached tmux session"
# ---------------------------------------------------------------------------
smoke_start_daemon

poll_until 15 1 "GET /api/director/configs to return 200" \
  bash -c "curl -fsS -m 3 '${API_BASE}/api/director/configs' >/dev/null"
note "API is up"

CONFIGS_JSON=$(curl -fsS -m 5 "${API_BASE}/api/director/configs")
python3 -c '
import json, sys
configs = json.loads(sys.argv[1])
names = [c.get("name") for c in configs]
assert "claude-director" in names, f"claude-director config missing, got: {names}"
' "$CONFIGS_JSON" || fail "claude-director director config is not available"
note "claude-director config available"

# ---------------------------------------------------------------------------
step "run Playwright director-new-session-attach spec"
# ---------------------------------------------------------------------------
export ORCHA_WEB_URL="$API_BASE"

(cd "${REPO_ROOT}/tools/browser-tests" && \
  node "$PLAYWRIGHT_BIN" test tests/director-new-session-attach.spec.js) \
  || { tail -30 "$DAEMON_LOG" >&2; fail "Playwright director-new-session-attach spec failed"; }

note "Playwright spec passed"

# ---------------------------------------------------------------------------
# Done
# ---------------------------------------------------------------------------
printf '\nNEW SESSION ATTACH E2E OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
