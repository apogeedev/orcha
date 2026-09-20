#!/usr/bin/env bash
# Smoke test: markdown card descriptions survive the orcha pipeline verbatim.
#
# Card descriptions are authored as markdown (headings, lists, GFM tables,
# fenced code). The tracker stores the markdown SOURCE — rendering belongs to
# the dashboard frontend — so every layer that carries a description must
# return the exact bytes an author wrote. orcha-2jfse2 is the live fixture
# card: its description (tests/testdata/markdown_description.md) reached a
# dispatched QA agent as written. This smoke pins the data-layer contract;
# DOM rendering of the card modal is regression-guarded separately by the
# browser-test suite.
#
# Exercised, against an isolated /tmp instance with its own bdd workspace and
# its own tmux session (never the live daemon and never the real repo
# workspace):
#   1. `bdd create --description-file` stores the fixture byte-for-byte and
#      `bdd show --json` returns those exact bytes (CLI/JSON round-trip).
#   2. `bdd show` human output still contains the structural markdown lines,
#      including the tab-indented line inside the go fence.
#   3. GET /api/issue/{id} — the endpoint the Status-page card modal reads —
#      serves the same bytes, with no HTML escaping or markdown-to-HTML
#      conversion in the transport layer.
#   4. `bdd search` finds the card by text inside a fenced code block.
#   5. `bdd update --description` (shell-argument path) stores the argument
#      verbatim: HTML special characters, quotes, and backticks survive.
#
# The seeded card carries no role/runtime labels and llm.base-url points at an
# unreachable port, so the daemon never classifies or dispatches it; the run
# is about description integrity, not dispatch (tests/smoke.sh owns that).
#
# Requirements: bdd, tmux, git, python3, curl, go (unless ORCHA_BIN is set).
#
# Environment overrides:
#   ORCHA_BIN   path to a pre-built orcha binary (default: built from source)
#   KEEP        set to 1 to skip teardown (useful for debugging)
#
# Exit code: 0 = all steps passed; non-zero prints which step failed.

set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"

KEEP=${KEEP:-0}
# Unreachable by construction (port 1 is not a listening service), so the
# daemon's classifier is skipped and the card is never routed or dispatched.
LLAMA_URL="http://127.0.0.1:1"
FIXTURE="${REPO_ROOT}/tests/testdata/markdown_description.md"

smoke_init markdown-desc
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git python3 curl
smoke_build_orcha
[[ -s "$FIXTURE" ]] || fail "fixture missing: $FIXTURE"

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR"
# ---------------------------------------------------------------------------
smoke_orcha_init
# The daemon refuses to start before setup (friendly hint, see
# tests/smoke_bootstrap.sh step 3); --yes auto-accepts the runes.
( cd "$PROJECT_DIR" && "$ORCHA_BIN" setup --yes ) \
  >"${LOG_DIR}/setup.log" 2>&1 || { cat "${LOG_DIR}/setup.log" >&2; fail "orcha setup --yes failed"; }
note "orcha setup --yes OK (role + conventions runes provisioned)"
smoke_write_config 1
note "config written: $CONFIG_PATH (no agents; classifier endpoint unreachable)"

# ---------------------------------------------------------------------------
step "seed card with the markdown fixture description"
# ---------------------------------------------------------------------------
sbdd list --all --json | python3 -c '
import json, sys
if json.load(sys.stdin):
    sys.exit("expected a fresh bdd workspace")'

CARD_ID=$(sbdd create "Markdown description test card" \
  --type task --priority 2 \
  --description-file "$FIXTURE" --silent | tr -d '[:space:]')
[[ -n "$CARD_ID" ]] || fail "could not create the markdown description card"
note "seeded card: $CARD_ID"

# ---------------------------------------------------------------------------
step "bdd show --json returns the description byte-for-byte"
# ---------------------------------------------------------------------------
sbdd show "$CARD_ID" --json | python3 -c '
import json, sys
rec = json.load(sys.stdin)
open(sys.argv[1], "w").write(rec.get("description") or "")' "${LOG_DIR}/roundtrip-create.md"
cmp "$FIXTURE" "${LOG_DIR}/roundtrip-create.md" \
  || fail "create round-trip: description differs from the fixture"
note "create round-trip is byte-identical ($(wc -c < "$FIXTURE") bytes)"

for needle in '##' '**' '```go' '| Column A |'; do
  grep -qF "$needle" "${LOG_DIR}/roundtrip-create.md" \
    || fail "description lost markdown source marker: $needle"
done
note "markdown source markers intact (stored verbatim, not pre-rendered)"

# ---------------------------------------------------------------------------
step "bdd show human output carries the structural markdown"
# ---------------------------------------------------------------------------
sbdd show "$CARD_ID" >"${LOG_DIR}/show-human.txt"
while IFS= read -r needle; do
  grep -qF "$needle" "${LOG_DIR}/show-human.txt" \
    || fail "human show output is missing: $needle"
done <<'NEEDLES'
# Markdown Check
## Section Two
| alpha    | beta     |
> quoted text here
```go
	fmt.Println("hello, playground") // comment
```bash
Text after the code blocks.
NEEDLES
note "headings, table, blockquote, fences, and the tab-indented go line all present"

# ---------------------------------------------------------------------------
step "start isolated daemon and read the card over the web API"
# ---------------------------------------------------------------------------
smoke_start_daemon

API_OUT="${LOG_DIR}/api-issue.json"
curl -fsS "${API_BASE}/api/issue/${CARD_ID}" -o "$API_OUT" \
  || fail "GET /api/issue/${CARD_ID} failed"
python3 - "$API_OUT" "${LOG_DIR}/roundtrip-api.md" <<'PYEOF'
import json, sys
body_path, out_path = sys.argv[1:3]
with open(body_path) as f:
    detail = json.load(f)
if detail.get("id") is None or detail.get("title") != "Markdown description test card":
    sys.exit("unexpected issue detail: id=%r title=%r" % (detail.get("id"), detail.get("title")))
if "<p>" in detail["description"] or "&quot;" in detail["description"] or "&amp;" in detail["description"]:
    sys.exit("transport layer HTML-escaped or pre-rendered the description")
open(out_path, "w").write(detail["description"])
PYEOF
cmp "$FIXTURE" "${LOG_DIR}/roundtrip-api.md" \
  || fail "web API round-trip: /api/issue description differs from the fixture"
note "GET /api/issue/${CARD_ID} serves the description byte-identical (dashboard modal data path)"

# ---------------------------------------------------------------------------
step "search finds text inside a fenced code block"
# ---------------------------------------------------------------------------
HIT=$(sbdd search "hello, playground" --json | python3 -c '
import json, sys
ids = [c["id"] for c in json.load(sys.stdin)]
print(ids[0] if ids else "")')
[[ "$HIT" == "$CARD_ID" ]] \
  || fail "bdd search did not surface $CARD_ID for fenced-code text (got: ${HIT:-nothing})"
note "search matched the go fence content"

# ---------------------------------------------------------------------------
step "update round-trip via the shell-argument path"
# ---------------------------------------------------------------------------
cat >"${LOG_DIR}/edited.md" <<'EDITED'
## Edited Description

- item with `code` and "double quotes"
- [link](https://example.com/?a=1&b=2)

> quote with <html> & ampersand

```bash
echo 'single quotes' # comment
```
EDITED
# $(cat) strips the trailing newline, which is what an agent's shell hands
# `bdd update --description`; the CLI must store exactly the argument it gets.
EDIT_DESC=$(cat "${LOG_DIR}/edited.md")
printf '%s' "$EDIT_DESC" >"${LOG_DIR}/edited.arg.md"
sbdd update "$CARD_ID" --description "$EDIT_DESC" >/dev/null \
  || fail "bdd update --description failed"
sbdd show "$CARD_ID" --json | python3 -c '
import json, sys
rec = json.load(sys.stdin)
open(sys.argv[1], "w").write(rec.get("description") or "")' "${LOG_DIR}/roundtrip-update.md"
cmp "${LOG_DIR}/edited.arg.md" "${LOG_DIR}/roundtrip-update.md" \
  || fail "update round-trip: stored description differs from the update argument"
note "update round-trip stored the argument verbatim (quotes, & and <html> intact)"

# ---------------------------------------------------------------------------
printf '\nSMOKE OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
